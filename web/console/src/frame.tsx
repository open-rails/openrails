/* eslint-disable react-refresh/only-export-components */
import { startTransition, useMemo, type ReactNode } from "react"
import { useLocation, useNavigate } from "react-router-dom"
import {
  AdminShell,
  BillingPageSkeleton,
  type BillingAdminNavigation,
} from "@openrails/billing-ui/admin"
import { useRedirect } from "./lib/redirect"

// Billing takes the console's colours (style.css).
export const BILLING_APPEARANCE = { theme: "inherit" } as const

// useShellNavigation is the console's router as the shell and the billing
// pages follow it: full paths beneath /admin.
export function useShellNavigation(): BillingAdminNavigation {
  const location = useLocation(),
    navigate = useNavigate(),
    redirect = useRedirect()
  return useMemo(
    () => ({
      pathname: "/admin" + location.pathname,
      search: location.search,
      navigate(to: string, options?: { replace?: boolean }) {
        const path = to.slice("/admin".length) || "/"
        startTransition(() => {
          if (options?.replace) redirect(path)
          else void navigate(path)
        })
      },
    }),
    [location.pathname, location.search, navigate, redirect]
  )
}

// ConsoleFrame holds the console's theme.
export function ConsoleFrame({
  theme = "light",
  children,
}: {
  theme?: "light" | "dark"
  children: ReactNode
}) {
  return (
    <div
      className={theme === "dark" ? "console-shell dark" : "console-shell"}
      data-theme={theme}
    >
      {children}
    </div>
  )
}

// A page before the session, the merchant and its access are known. Billing
// (where the console opens) shows its page's placeholders.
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
      <BillingPageSkeleton path={billing} appearance={BILLING_APPEARANCE} />
    )
  return (
    <p role="status" className="console-empty">
      Loading…
    </p>
  )
}

// ConsoleLoading is the console's shell before the session is back: it
// shows at once and fills in as what it shows is known.
export function ConsoleLoading() {
  const navigation = useShellNavigation()
  return (
    <ConsoleFrame>
      <AdminShell
        navigation={navigation}
        sections={[]}
        loading
        appearance={BILLING_APPEARANCE}
      >
        <PageLoading />
      </AdminShell>
    </ConsoleFrame>
  )
}
