import { useMemo } from "react"
import { useQuery } from "@tanstack/react-query"
import {
  CreditCardIcon,
  DashboardCircleIcon,
  Database01Icon,
  PackageIcon,
  RepeatIcon,
  Settings01Icon,
  UserGroupIcon,
  Wrench01Icon,
} from "@hugeicons/core-free-icons"
import type { AdminAccess } from "@openrails/billing-ui/wire"
import { useAdminContext } from "./context"
import type { AdminNavItem } from "./shell/admin-shell"

type Grant = (access: AdminAccess, usage: boolean) => boolean

const metrics: Grant = (a) => a.metrics === true
const support: Grant = (a) => a.admin === "read" || a.admin === "update"
const catalog: Grant = (a) => a.catalog === "read" || a.catalog === "update"
const metering: Grant = (a, usage) => usage && catalog(a, usage)
const config: Grant = (a) =>
  a.merchant_config === "read" || a.merchant_config === "update"
const pending: Grant = (a) =>
  a.pending_actions === "read" || a.pending_actions === "update"
const ops: Grant = (a, usage) => config(a, usage) || pending(a, usage)

interface Entry {
  title: string
  path: string
  icon?: AdminNavItem["icon"]
  grant?: Grant
  items?: { title: string; path: string; grant?: Grant }[]
}

const billing: Entry[] = [
  {
    title: "Dashboard",
    path: "/",
    icon: DashboardCircleIcon,
    grant: metrics,
    items: [
      { title: "Overview", path: "/" },
      { title: "Reports", path: "/reports" },
    ],
  },
  {
    title: "Customers",
    path: "/customers",
    icon: UserGroupIcon,
    grant: support,
    items: [
      { title: "All customers", path: "/customers" },
      { title: "Shared cards", path: "/customers/shared-cards" },
    ],
  },
  {
    title: "Subscriptions",
    path: "/subscriptions",
    icon: RepeatIcon,
    grant: support,
    items: [
      { title: "All subscriptions", path: "/subscriptions" },
      { title: "Dunning", path: "/subscriptions/dunning" },
    ],
  },
  {
    title: "Payments",
    path: "/payments",
    icon: CreditCardIcon,
    grant: support,
    items: [
      { title: "Payments", path: "/payments" },
      { title: "Health", path: "/payments/health", grant: metrics },
    ],
  },
  {
    title: "Checkout sessions",
    path: "/checkout-sessions",
    icon: CreditCardIcon,
    grant: support,
  },
  {
    title: "Invoices",
    path: "/invoices",
    icon: CreditCardIcon,
    grant: support,
    items: [
      { title: "Invoices", path: "/invoices" },
      { title: "Credit notes", path: "/invoices/credit-notes" },
    ],
  },
  {
    title: "Catalog",
    path: "/catalog",
    icon: PackageIcon,
    grant: catalog,
    items: [
      { title: "Products and prices", path: "/catalog" },
      { title: "Discounts", path: "/catalog/discounts" },
      { title: "Metering", path: "/catalog/metering", grant: metering },
    ],
  },
  {
    title: "Ops",
    path: "/ops/incidents",
    icon: Wrench01Icon,
    grant: ops,
    items: [
      { title: "Incidents", path: "/ops/incidents", grant: config },
      {
        title: "Pending actions",
        path: "/ops/pending-actions",
        grant: pending,
      },
      { title: "Connections", path: "/ops/connections", grant: config },
    ],
  },
  {
    title: "Data",
    path: "/data/provider-imports",
    icon: Database01Icon,
    grant: config,
    items: [{ title: "Provider imports", path: "/data/provider-imports" }],
  },
]

/**
 * BillingAdmin's pages the caller may open at basePath, for the host's
 * shell: the Billing section's items and the merchant's Settings. usage:
 * the deployment serves usage (GET /v1/config).
 */
export function billingNav(
  access: AdminAccess,
  basePath: string,
  usage = true
): { items: AdminNavItem[]; settings: AdminNavItem } {
  const base = basePath.replace(/\/$/, "")
  const href = (path: string) => (path === "/" ? base || "/" : base + path)
  const allowed = (grant?: Grant) => !grant || grant(access, usage)
  return {
    items: billing
      .filter((entry) => allowed(entry.grant))
      .map((entry) => {
        const items = entry.items?.filter((item) => allowed(item.grant))
        // A section opens on its first page the caller may open.
        return {
          title: entry.title,
          href: href(items?.[0]?.path ?? entry.path),
          icon: entry.icon,
          items: items?.map((item) => ({
            title: item.title,
            href: href(item.path),
          })),
        }
      }),
    settings: {
      title: "Settings",
      href: href("/settings"),
      icon: Settings01Icon,
      ...(allowed(config)
        ? {
            items: [
              { title: "General", href: href("/settings") },
              { title: "Tax", href: href("/settings/tax") },
              { title: "Webhooks", href: href("/settings/webhooks") },
            ],
          }
        : {}),
    },
  }
}

/**
 * The billing pages the caller may open, for the host shell's sidebar; null
 * until their access is known.
 */
export function useBillingNav(): {
  items: AdminNavItem[]
  settings: AdminNavItem
} | null {
  const { services, basePath } = useAdminContext()
  const access = useQuery(services.adminQueries.access()).data
  const usage = useQuery(services.adminQueries.config()).data?.usage ?? true
  return useMemo(
    () => (access ? billingNav(access, basePath, usage) : null),
    [access, basePath, usage]
  )
}
