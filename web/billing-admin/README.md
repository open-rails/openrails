# @openrails/billing-admin

OpenRails staff billing administration in the browser: `AdminConsole`,
`AdminShell`, `BillingAdmin`, `BillingCustomerSummary`, and their helpers.
Customer purchase and self-service components ship separately in
[`@openrails/billing-ui`](../billing-ui/README.md).

| Import | Contents |
|---|---|
| `@openrails/billing-admin` | `AdminConsole`, `AdminShell`, `BillingAdmin`, `BillingAdminProvider`, `BillingAdminPages`, `BillingNotifications`, `BillingCustomerSummary`, `useHistoryNavigation`, and helpers |
| `@openrails/billing-admin/styles.css` | Scoped admin stylesheet (`.orba`) |

Each OpenRails release `vX.Y.Z` publishes `@openrails/billing-admin@X.Y.Z` with
provenance; pin the exact version: `pnpm add @openrails/billing-admin@X.Y.Z`.
Requires React 18 or 19 (`>=18 <20`) and `@tanstack/react-query` (`>=5 <6`).

## Embedding billing pages

`AdminShell` is the admin's shell (merchant switcher, sidebar navigation, top
bar with breadcrumb, actions, and profile menu). `BillingAdmin` renders the
billing pages alone, content only, inside your own shell or `AdminShell`:

```tsx
import { BillingAdmin } from "@openrails/billing-admin"
import "@openrails/billing-admin/styles.css"

<BillingAdmin
  baseUrl="/billing/v1"
  auth={auth}
  basePath="/admin/billing"
  navigation={{ pathname, search, navigate }}
  appearance={{ theme: "inherit" }}
/>
```

To put billing's navigation and incident bell in `AdminShell`, wrap it in
`BillingAdminProvider` (same props) and render `BillingAdminPages` as the page;
inside it `useBillingNav()` returns the Billing section's items and the
merchant's Settings entry, and `BillingNotifications` renders the bell.
`billingNav(access, basePath)` returns the same list for a custom shell.

## `AdminConsole`

`AdminConsole` composes `AdminShell` and billing administration without coupling
to any specific auth library. Pass your authenticated `auth` transport, optional
`session` / `account` / `renderSignIn` controls, and an optional `accounts`
section (for example AuthKit's `<AuthAdmin>` or your own user directory):

```tsx
import { AdminConsole } from "@openrails/billing-admin"
import "@openrails/billing-admin/styles.css"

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

When you pass `accounts`, its `render` callback receives `{ basePath, navigation, billing }`,
where `billing.renderCustomerSummary(id)` and `billing.loadConfirmWarnings(id)`
embed OpenRails customer billing details and ban/delete warnings inside your
user directory.

`AdminConsole` sets up no step-up. AuthKit asks for a recent sign-in before its sensitive admin writes, so wrap `AuthAdmin` in `StepUpProvider` and pass it `useStepUpGuard()`; without the guard those writes fail with "sign in again" instead of prompting for it:

```tsx
import { StepUpProvider, useStepUpGuard } from "@openrails/auth-ui"
import { AuthAdmin, type AuthAdminProps } from "@openrails/auth-ui/admin"

function GuardedAuthAdmin(props: AuthAdminProps) {
  return <AuthAdmin {...props} guard={useStepUpGuard()} />
}

<AdminConsole
  {...consoleProps}
  accounts={{
    allowed: canAdministerAccounts,
    render: ({ basePath, navigation }) => (
      <StepUpProvider key={user.id}>
        <GuardedAuthAdmin auth={auth} basePath={basePath} navigation={navigation} />
      </StepUpProvider>
    ),
  }}
/>
```

## Notes

- `auth` supplies `authFetch` (and `resourceFetch` with `exchange`); the
  components store no tokens. Mount for the signed-in person and remount when
  that person changes. Each page shows only to whoever holds its permission
  (`GET /v1/access`); the API enforces every request.
- `merchant` fixes the merchant; `AdminShell`'s `merchants` and
  `onMerchantChange` switch it. `settingsTabs`, `customerPanels`, and `userHref`
  add your content.
- Keep each prop the same object while it holds (memoize `navigation` and
  callbacks): a new reference re-renders every billing page.
- `useBillingAdminAccess` reads the staff member's access for your navigation;
  pass what it read as `access` so the console opens without reading it again.
- `BillingCustomerSummary` previews a customer's billing on your page;
  `billingConfirmWarnings` and `loadBillingConfirmWarnings` word a ban or
  deletion warning (neither cancels subscriptions).

## Developing

Build `@openrails/billing-ui` first, then run:

- `pnpm critical:build` — builds the package and its Playwright harness bundle
- `pnpm critical:static` — runs typecheck, eslint, and packed-artifact checks

## License

MIT; see [LICENSE](LICENSE). Only the browser UI packages (`@openrails/billing-ui`
and `@openrails/billing-admin`) are MIT: the rest of the OpenRails repository is
under the Elastic License 2.0 (ELv2).
