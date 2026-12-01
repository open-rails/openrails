import { AdminMessage } from "#orck/admin/ui-context"
import { lazy, Suspense, type ComponentType } from "react"
import { PageSkeleton } from "./components/page-skeleton"
import { RouteParams, useLocation } from "./router"

// A page's code loads when it is opened, or earlier when preloaded.
function page(path: string, load: () => Promise<ComponentType>) {
  const module = () => load().then((Component) => ({ default: Component }))
  return { path, load: module, Component: lazy(module) }
}

const routes = [
  page("/payments/attempts", () =>
    import("./pages/payments/attempts").then((m) => m.AttemptsPage)
  ),
  page("/catalog/metering", () =>
    import("./pages/catalog/metering").then((m) => m.CatalogMeteringPage)
  ),
  page("/payments/health", () =>
    import("./pages/payments/health").then((m) => m.PaymentHealthPage)
  ),
  page("/payments/cycles", () =>
    import("./pages/payments/attempts").then((m) => m.CyclesPage)
  ),
  page("/catalog/prices", () =>
    import("./pages/catalog").then((m) => m.CatalogPricesPage)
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
  page("/payments", () =>
    import("./pages/payments").then((m) => m.PaymentsPage)
  ),
  page("/settings", () =>
    import("./pages/settings").then((m) => m.SettingsPage)
  ),
  page("/reports", () =>
    import("./pages/dashboard/reports").then((m) => m.ReportsPage)
  ),
  page("/catalog", () =>
    import("./pages/catalog").then((m) => m.CatalogProductsPage)
  ),
  page("/invoices", () =>
    import("./pages/invoices").then((m) => m.InvoicesPage)
  ),
  page("/ops/imports", () =>
    import("./pages/imports").then((m) => m.ImportsPage)
  ),
  page("/ops/imports/:id", () =>
    import("./pages/imports/detail").then((m) => m.ImportDetailPage)
  ),
  page("/ops/imports/:id/records", () =>
    import("./pages/imports/records").then((m) => m.ImportRecordsPage)
  ),
  page("/ops/provider-prices", () =>
    import("./pages/provider-prices").then((m) => m.ProviderPricesPage)
  ),
  page("/ops/proposals", () =>
    import("./pages/proposals").then((m) => m.ProposalsPage)
  ),
  page("/ops/access-report", () =>
    import("./pages/access-report").then((m) => m.AccessReportPage)
  ),
  page("/ops/pending-actions", () =>
    import("./pages/pending-actions").then((m) => m.PendingActionsPage)
  ),
  page("/ops/parked", () => import("./pages/parked").then((m) => m.ParkedPage)),
  page("/ops/signals", () =>
    import("./pages/ops/signals").then((m) => m.SignalsPage)
  ),
  page("/ops", () => import("./pages/ops").then((m) => m.OpsPage)),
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
  page("/payments/cycles/:id", () =>
    import("./pages/payments/attempts").then((m) => m.CycleDetailPage)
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
  void matchAdminRoute(pathname)?.load()
}

export function AdminPages() {
  const { pathname } = useLocation()
  const match = matchAdminRoute(pathname)
  if (!match)
    return (
      <p role="status">
        <AdminMessage id={"This billing page does not exist."} />
      </p>
    )
  return (
    <RouteParams params={match.params}>
      <Suspense fallback={<PageSkeleton path={pathname} />}>
        <match.Component />
      </Suspense>
    </RouteParams>
  )
}
