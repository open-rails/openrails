import { HugeiconsIcon } from "@hugeicons/react"
import { useAdminContext } from "#orba/context"
import { useAccess } from "#orba/lib/capabilities"
import { isTestMerchant } from "#orba/lib/environment"
import { cn } from "#orba/lib/utils"
import { useBillingNav } from "#orba/navigation"
import { Link, useLocation } from "#orba/router"
import { preloadAdminPage } from "#orba/routes"
import type { AdminNavItem } from "#orba/shell/admin-shell"
import { AdminMessage, useAdminUI } from "#orba/ui-context"
import { BillingNotifications } from "./notification-bell"

interface StandaloneNavSubItem {
  title: string
  to: string
}

interface StandaloneNavEntry {
  title: string
  to: string
  icon?: AdminNavItem["icon"]
  items?: StandaloneNavSubItem[]
}

function toRelativePath(href: string, basePath: string): string {
  const base = basePath.replace(/\/$/, "")
  if (!base) return href || "/"
  if (href === base || href === base + "/") return "/"
  if (href.startsWith(base + "/")) return href.slice(base.length)
  return href || "/"
}

function normalizePath(pathname: string): string {
  if (!pathname || pathname === "/") return "/"
  return pathname.replace(/\/+$/, "") || "/"
}

function within(pathname: string, target: string): boolean {
  if (target === "/") return pathname === "/"
  return pathname === target || pathname.startsWith(target + "/")
}

function activePath(
  entries: StandaloneNavEntry[],
  pathname: string
): string | undefined {
  let best: string | undefined
  for (const entry of entries) {
    const candidates = [entry.to, ...(entry.items ?? []).map((i) => i.to)]
    for (const candidate of candidates) {
      if (
        within(pathname, candidate) &&
        candidate.length > (best?.length ?? -1)
      )
        best = candidate
    }
  }
  return best
}

/**
 * Compact built-in billing navigation bar rendered by standalone
 * `<BillingAdmin />` by default (`navigationChrome="bar"`). Provides
 * permission-filtered section links, an active-section sub-navigation row, and
 * `<BillingNotifications />` so drop-in hosts work without wiring a custom shell.
 */
export function StandaloneNavBar() {
  const { text } = useAdminUI()
  const { host, activeMerchant, basePath } = useAdminContext()
  const access = useAccess()
  const nav = useBillingNav()
  const { pathname } = useLocation()

  if (!access || !nav) return null
  if (
    activeMerchant.id &&
    access.scope_id &&
    activeMerchant.id !== access.scope_id
  )
    return null

  const showSettings =
    Boolean(nav.settings) &&
    (access.merchant_config === "read" ||
      access.merchant_config === "update" ||
      (host.settingsTabs?.length ?? 0) > 0)

  const rawEntries: AdminNavItem[] = showSettings
    ? [...nav.items, nav.settings]
    : nav.items

  if (rawEntries.length === 0) return null

  const entries: StandaloneNavEntry[] = rawEntries.map((item) => ({
    title: item.title,
    to: toRelativePath(item.href, basePath),
    icon: item.icon,
    items: item.items?.map((sub) => ({
      title: sub.title,
      to: toRelativePath(sub.href, basePath),
    })),
  }))

  const current = normalizePath(pathname)
  const active = activePath(entries, current)
  const activeEntry = entries.find(
    (entry) =>
      entry.to === active || entry.items?.some((sub) => sub.to === active)
  )
  const subItems =
    activeEntry?.items && activeEntry.items.length > 1
      ? activeEntry.items
      : undefined

  const testMode = isTestMerchant(activeMerchant)

  return (
    <div data-billing-standalone-nav="" className="mb-6">
      {testMode && (
        <div
          role="status"
          data-test-mode-banner=""
          className="mb-2 flex flex-wrap items-center gap-2 rounded-md border border-amber-500/40 bg-amber-500/15 px-3 py-1.5 text-xs font-medium text-amber-950 dark:border-amber-400/30 dark:bg-amber-500/20 dark:text-amber-100"
        >
          <span
            data-test-mode-badge=""
            className="inline-flex items-center rounded-full bg-amber-500 px-2 py-0.5 text-[11px] font-semibold tracking-wide text-amber-950 uppercase"
          >
            <AdminMessage id={"Test mode"} />
          </span>
          <span>
            <AdminMessage
              id={
                "Viewing test data. No real money moves in this environment."
              }
            />
          </span>
        </div>
      )}
      <div className="flex items-center justify-between gap-2 border-b border-border">
        <nav
          aria-label={text("Billing navigation")}
          className="flex min-w-0 flex-1 items-center gap-1 overflow-x-auto"
        >
          {entries.map((entry) => {
            const isActive = entry === activeEntry
            const hasSubNav = isActive && Boolean(subItems)
            return (
              <Link
                key={entry.to}
                to={entry.to}
                aria-current={isActive && !hasSubNav ? "page" : undefined}
                data-active={isActive ? "" : undefined}
                onMouseEnter={() => preloadAdminPage(entry.to)}
                onFocus={() => preloadAdminPage(entry.to)}
                className={cn(
                  "relative inline-flex shrink-0 items-center gap-1.5 px-2.5 py-2.5 text-sm font-medium whitespace-nowrap transition-colors focus-visible:outline-2 focus-visible:outline-offset-[-2px] focus-visible:outline-ring pointer-coarse:min-h-10",
                  isActive
                    ? "text-foreground after:absolute after:inset-x-2 after:bottom-0 after:h-0.5 after:bg-primary"
                    : "text-muted-foreground hover:text-foreground"
                )}
              >
                {entry.icon && (
                  <HugeiconsIcon
                    icon={entry.icon}
                    aria-hidden="true"
                    className="size-4 shrink-0"
                  />
                )}
                <span>
                  <AdminMessage id={entry.title} />
                </span>
              </Link>
            )
          })}
        </nav>
        <div className="flex shrink-0 items-center pl-2 empty:hidden">
          <BillingNotifications />
        </div>
      </div>
      {subItems && activeEntry && (
        <nav
          aria-label={text(activeEntry.title)}
          data-billing-standalone-subnav=""
          className="flex items-center gap-1 overflow-x-auto border-b border-border py-1.5"
        >
          {subItems.map((sub) => {
            const isSubActive = sub.to === active
            return (
              <Link
                key={sub.to}
                to={sub.to}
                aria-current={isSubActive ? "page" : undefined}
                data-active={isSubActive ? "" : undefined}
                onMouseEnter={() => preloadAdminPage(sub.to)}
                onFocus={() => preloadAdminPage(sub.to)}
                className={cn(
                  "inline-flex shrink-0 items-center rounded-md px-2.5 py-1 text-xs font-medium whitespace-nowrap transition-colors focus-visible:outline-2 focus-visible:outline-ring pointer-coarse:min-h-10",
                  isSubActive
                    ? "bg-muted text-foreground ring-1 ring-border"
                    : "text-muted-foreground hover:bg-muted/60 hover:text-foreground"
                )}
              >
                <AdminMessage id={sub.title} />
              </Link>
            )
          })}
        </nav>
      )}
    </div>
  )
}
