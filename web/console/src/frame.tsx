/* eslint-disable react-refresh/only-export-components */
import type { ReactNode } from "react"
import { Link, useLocation } from "react-router-dom"
import { BillingAdminSkeleton } from "@openrails/billing-ui/admin"

export const BILLING_APPEARANCE = { theme: "inherit" } as const

// The console's frame: header, tabs and page. It shows at once, before the
// session is restored; each part fills in when what it shows is known.
export function ConsoleShell({
  theme = "light",
  header,
  tabs,
  children,
}: {
  theme?: "light" | "dark"
  header?: ReactNode
  tabs?: ReactNode
  children: ReactNode
}) {
  return (
    <div
      className={`console-shell ${theme === "dark" ? "dark" : ""}`}
      data-theme={theme}
    >
      <header className="console-header">
        <Link to="/">OpenRails</Link>
        {header}
      </header>
      <nav className="console-tabs" aria-label="Console">
        {tabs}
      </nav>
      {children}
    </div>
  )
}

// A page before the session, the merchant and its access are known. Billing
// (where the console opens) shows its frame with every figure a placeholder.
export function PageLoading() {
  const { pathname } = useLocation()
  const billing =
    pathname === "/"
      ? "/"
      : pathname === "/billing" || pathname.startsWith("/billing/")
        ? pathname.slice("/billing".length)
        : null
  if (billing !== null)
    return (
      <BillingAdminSkeleton path={billing} appearance={BILLING_APPEARANCE} />
    )
  return (
    <p role="status" className="console-empty">
      Loading…
    </p>
  )
}

export function ConsoleLoading() {
  return (
    <ConsoleShell>
      <PageLoading />
    </ConsoleShell>
  )
}
