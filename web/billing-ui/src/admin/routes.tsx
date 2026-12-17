import { lazy, Suspense, type ComponentType } from "react"
import { PageSkeleton } from "./components/page-skeleton"
import { RouteParams, useLocation } from "./router"

// A page's code loads when it is opened, or earlier when preloaded.
function page(path: string, load: () => Promise<ComponentType>) {
  let pending: Promise<{ default: ComponentType }> | undefined
  const module = () =>
    (pending ??= load().then(
      (Component) => ({ default: Component }),
      (error) => {
        pending = undefined
        throw error
      }
    ))
  return { path, load: module, Component: lazy(module) }
}

/** Top sidebar routes warmed during idle time after initial mount. */
export const WARM_ADMIN_ROUTES = [
  "/",
  "/customers",
  "/subscriptions",
  "/payments",
  "/invoices",
  "/catalog",
  "/settings",
  "/ops/connections",
  "/ops/incidents",
] as const

function stripQueryAndHash(pathname: string): string {
  const cut = pathname.search(/[?#]/)
  return cut === -1 ? pathname : pathname.slice(0, cut)
}

/**
 * Resolves a host href (e.g. `/admin/billing/customers`) into an admin-relative
 * route pathname (e.g. `/customers`), or `null` when outside `basePath`.
 */
export function toAdminRelativePath(
  href: string,
  basePath?: string
): string | null {
  if (/^(?:[a-z][a-z\d+.-]*:|\/\/)/i.test(href)) return null
  const path = stripQueryAndHash(href)
  if (!basePath) return path || "/"
  const base = basePath.replace(/\/$/, "")
  if (!base) return path || "/"
  if (path === base || path === base + "/") return "/"
  if (path.startsWith(base + "/")) return path.slice(base.length)
  return null
}

const routes = [
  page("/catalog/discounts", () =>
    import("./pages/catalog/discounts").then((m) => m.DiscountsPage)
  ),
  page("/catalog/metering", () =>
    import("./pages/catalog/metering").then((m) => m.CatalogMeteringPage)
  ),
  page("/payments/health", () =>
    import("./pages/payments/health").then((m) => m.PaymentHealthPage)
  ),
  page("/subscriptions/dunning", () =>
    import("./pages/subscriptions/dunning-page").then((m) => m.DunningPage)
  ),
  page("/subscriptions", () =>
    import("./pages/subscriptions").then((m) => m.SubscriptionsPage)
  ),
  page("/customers", () =>
    import("./pages/customers").then((m) => m.CustomersPage)
  ),
  page("/customers/shared-cards", () =>
    import("./pages/customers/shared-cards").then((m) => m.SharedCardsPage)
  ),
  page("/customers/expiring-cards", () =>
    import("./pages/customers/expiring-cards").then((m) => m.ExpiringCardsPage)
  ),
  page("/payments", () =>
    import("./pages/payments").then((m) => m.PaymentsPage)
  ),
  page("/settings/psps", () =>
    import("./pages/settings").then((m) => m.PSPSettingsPage)
  ),
  page("/settings/tax", () =>
    import("./pages/settings/tax").then((m) => m.TaxSettingsPage)
  ),
  page("/settings", () =>
    import("./pages/settings").then((m) => m.SettingsPage)
  ),
  page("/reports", () =>
    import("./pages/dashboard/reports").then((m) => m.ReportsPage)
  ),
  page("/catalog", () => import("./pages/catalog").then((m) => m.CatalogPage)),
  page("/invoices/credit-notes", () =>
    import("./pages/invoices/credit-notes").then((m) => m.CreditNotesPage)
  ),
  page("/invoices", () =>
    import("./pages/invoices").then((m) => m.InvoicesPage)
  ),
  page("/checkout-sessions", () =>
    import("./pages/checkout-sessions").then((m) => m.CheckoutSessionsPage)
  ),
  page("/checkout-sessions/:id", () =>
    import("./pages/checkout-sessions").then((m) => m.CheckoutSessionDetailPage)
  ),
  page("/data/provider-imports", () =>
    import("./pages/imports").then((m) => m.ImportsPage)
  ),
  page("/data/provider-imports/:id", () =>
    import("./pages/imports").then((m) => m.ImportDetailRedirectPage)
  ),
  page("/data/provider-imports/:id/records", () =>
    import("./pages/imports").then((m) => m.ImportRecordsRedirectPage)
  ),
  page("/ops/incidents", () =>
    import("./pages/incidents").then((m) => m.IncidentsPage)
  ),
  page("/ops/incidents/:id", () =>
    import("./pages/incidents/detail").then((m) => m.IncidentDetailPage)
  ),
  page("/ops/pending-actions", () =>
    import("./pages/ops/pending-actions").then((m) => m.PendingActionsPage)
  ),
  page("/ops/duplicate-resolutions", () =>
    import("./pages/ops/duplicate-resolutions").then(
      (m) => m.DuplicateResolutionsPage
    )
  ),
  page("/ops/connections/imports/:id/records", () =>
    import("./pages/imports/records").then((m) => m.ImportRecordsPage)
  ),
  page("/ops/connections/imports/:id", () =>
    import("./pages/imports/detail").then((m) => m.ImportDetailPage)
  ),
  page("/ops/connections", () =>
    import("./pages/ops/connections").then((m) => m.ConnectionsPage)
  ),
  page("/", () => import("./pages/dashboard").then((m) => m.DashboardPage)),
  page("/customers/:customerId", () =>
    import("./pages/customers/detail").then((m) => m.CustomerDetailPage)
  ),
  page("/payments/attempts/:id", () =>
    import("./pages/payments/attempts").then((m) => m.AttemptDetailPage)
  ),
  page("/catalog/metering/:key", () =>
    import("./pages/catalog/metering").then((m) => m.MeterDetailPage)
  ),
  page("/catalog/prices/:id", () =>
    import("./pages/catalog/price-detail").then((m) => m.PriceDetailPage)
  ),
  page("/subscriptions/:id", () =>
    import("./pages/subscriptions/detail").then((m) => m.SubscriptionDetailPage)
  ),
  page("/payments/:id", () =>
    import("./pages/payments/detail").then((m) => m.PaymentDetailPage)
  ),
  page("/invoices/:id", () =>
    import("./pages/invoices/detail").then((m) => m.InvoiceDetailPage)
  ),
]

export function matchAdminRoute(pathname: string) {
  for (const { path, Component, load } of routes) {
    const actual = pathname.replace(/\/$/, "").split("/")
    const expected = path === "/" ? [""] : path.split("/")
    const params: Record<string, string> = {}
    if (actual.length !== expected.length) continue
    if (
      !expected.every((part, i) => {
        if (part.startsWith(":")) {
          try {
            params[part.slice(1)] = decodeURIComponent(actual[i])
            return true
          } catch {
            return false
          }
        }
        return part === actual[i]
      })
    )
      continue
    return { Component, load, params }
  }
}

/** Starts loading the code of the page at pathname. */
export function preloadAdminPage(pathname: string) {
  const clean = stripQueryAndHash(pathname)
  if (!clean) return
  void matchAdminRoute(clean)
    ?.load()
    .catch(() => {})
}

export function AdminPages() {
  const { pathname } = useLocation()
  const match = matchAdminRoute(pathname)
  if (!match) return <p role="status">This billing page does not exist.</p>
  return (
    <RouteParams params={match.params}>
      <Suspense fallback={<PageSkeleton path={pathname} />}>
        <match.Component key={pathname} />
      </Suspense>
    </RouteParams>
  )
}
