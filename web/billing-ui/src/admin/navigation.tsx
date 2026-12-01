import {
  CreditCardIcon,
  DashboardCircleIcon,
  PackageIcon,
  RepeatIcon,
  Settings01Icon,
  UserGroupIcon,
  Wrench01Icon,
} from "@hugeicons/core-free-icons"
import type { AdminAccess } from "#orck/client/generated/wire"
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
      { title: "Attempts", path: "/payments/attempts" },
      { title: "Renewals", path: "/payments/cycles" },
    ],
  },
  {
    title: "Invoices",
    path: "/invoices",
    icon: CreditCardIcon,
    grant: support,
  },
  {
    title: "Catalog",
    path: "/catalog",
    icon: PackageIcon,
    grant: catalog,
    items: [
      { title: "Products", path: "/catalog" },
      { title: "Prices", path: "/catalog/prices" },
      { title: "Metering", path: "/catalog/metering", grant: metering },
    ],
  },
  {
    title: "Ops",
    path: "/ops",
    icon: Wrench01Icon,
    grant: ops,
    items: [
      { title: "Findings", path: "/ops", grant: config },
      {
        title: "Pending actions",
        path: "/ops/pending-actions",
        grant: pending,
      },
      { title: "Access report", path: "/ops/access-report", grant: pending },
      { title: "Signals", path: "/ops/signals", grant: metrics },
      { title: "Proposals", path: "/ops/proposals", grant: config },
      { title: "PSP imports", path: "/ops/imports", grant: config },
      { title: "Provider prices", path: "/ops/provider-prices", grant: config },
      { title: "Parked", path: "/ops/parked", grant: config },
    ],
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
      .map((entry) => ({
        title: entry.title,
        href: href(entry.path),
        icon: entry.icon,
        items: entry.items
          ?.filter((item) => allowed(item.grant))
          .map((item) => ({ title: item.title, href: href(item.path) })),
      })),
    settings: {
      title: "Settings",
      href: href("/settings"),
      icon: Settings01Icon,
    },
  }
}
