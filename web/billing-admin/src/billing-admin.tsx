import { AdminMessage, AdminUIContext, PortalContext } from "./ui-context"
import {
  Component,
  Fragment,
  memo,
  useEffect,
  useId,
  useMemo,
  useRef,
  useCallback,
  useLayoutEffect,
  useState,
  type ReactNode,
} from "react"
import { QueryClientProvider, useQuery } from "@tanstack/react-query"
import { appearanceStyle } from "@openrails/billing-ui/react"
import type { AdminAccess } from "@openrails/billing-ui/wire"
import {
  AdminContext,
  createAdminServices,
  useAdminContext,
  type AdminContextValue,
} from "./context"
import { AdminRouter, useLocation } from "./router"
import { AdminPages, matchAdminRoute, preloadAdminPage } from "./routes"
import { ConfirmProvider } from "./components/confirm"
import { NoAccess } from "./components/no-access"
import { NotificationBell } from "./components/notification-bell"
import { PageSkeleton } from "./components/page-skeleton"
import { Toaster } from "./components/ui/sonner"
import { RouteError } from "./components/route-error"
import { hasAnyArea, useMerchantConfig } from "./lib/capabilities"
import { createAdminQueryClient } from "./lib/query-client"
import { errorText } from "./lib/error-text"
import { billingNav } from "./navigation"
import type { AdminNavItem } from "./shell/admin-shell"
import type { BillingAdminMerchant, BillingAdminProps } from "./types"
import { useAdminTheme } from "./theme"

const merchantFrom = (
  merchant: string | BillingAdminMerchant
): BillingAdminMerchant =>
  typeof merchant === "string" ? { id: merchant, slug: merchant } : merchant

/**
 * Staff billing pages inside the host's app: content only, beneath the
 * host's shell (AdminShell, or its own) at basePath.
 */
export function BillingAdmin(props: BillingAdminProps) {
  const theme = useAdminTheme(props.appearance?.theme)
  return (
    <BillingAdminProvider {...props}>
      <div
        lang={props.language ?? "en"}
        className={["orba", props.className].filter(Boolean).join(" ")}
        data-orba-theme={theme}
        style={{ ...appearanceStyle(props.appearance, "orba"), ...props.style }}
      >
        <BillingAdminPages />
      </div>
    </BillingAdminProvider>
  )
}

/**
 * BillingAdmin's connection, merchant, router and caches for everything
 * beneath it: its pages (BillingAdminPages), the bell
 * (BillingNotifications) and its navigation (useBillingNav), so a host's
 * shell around the pages shares them.
 */
export function BillingAdminProvider(
  props: Omit<BillingAdminProps, "className" | "style"> & {
    children: ReactNode
  }
) {
  const [connection, setConnection] = useState({
    auth: props.auth,
    baseUrl: props.baseUrl,
    generation: 0,
  })
  if (connection.auth !== props.auth || connection.baseUrl !== props.baseUrl)
    setConnection({
      auth: props.auth,
      baseUrl: props.baseUrl,
      generation: connection.generation + 1,
    })
  return <ProviderInstance key={connection.generation} {...props} />
}

function ProviderInstance(
  props: Omit<BillingAdminProps, "className" | "style"> & {
    children: ReactNode
  }
) {
  const theme = useAdminTheme(props.appearance?.theme)
  const namespace = useId()
  const [portal, setPortal] = useState<HTMLDivElement | null>(null)
  const activeMerchant = useMemo(
    () =>
      props.merchant
        ? merchantFrom(props.merchant)
        : { id: "", slug: "", display_name: "Billing" },
    [props.merchant]
  )
  const scope = `${props.baseUrl}:${activeMerchant.id}:${activeMerchant.slug}`
  const currentScope = useRef<string | undefined>(scope)
  useLayoutEffect(() => {
    currentScope.current = scope
    return () => {
      currentScope.current = undefined
    }
  }, [scope])
  const isCurrent = useCallback(() => currentScope.current === scope, [scope])
  const queryClient = useMemo(
    () => props.queryClient ?? createAdminQueryClient(namespace),
    [namespace, props.queryClient]
  )
  const services = useMemo(
    () =>
      // The factory captures this callback; only request-time checks read the ref.
      // eslint-disable-next-line react-hooks/refs
      createAdminServices({
        namespace,
        isCurrent,
        baseUrl: props.baseUrl,
        auth: props.auth,
        merchant: activeMerchant,
        exchange: props.exchange,
      }),
    [
      isCurrent,
      namespace,
      props.baseUrl,
      props.auth,
      props.exchange,
      activeMerchant,
    ]
  )
  // The host's read of the caller's access at this merchant is the first:
  // seeded before any page asks (as hydration does), it is not read again.
  const { access } = props
  useMemo(() => {
    if (access && activeMerchant.id && access.scope_id === activeMerchant.id)
      queryClient.setQueryData(services.adminQueries.access().queryKey, access)
  }, [access, activeMerchant.id, queryClient, services])
  // A host's render that changes nothing here (a token refresh) re-renders no
  // page: the contexts keep their values and the pages are memoized.
  const { settingsTabs, customerPanels, userHref } = props
  const hostTheme = props.appearance?.theme
  const host = useMemo(
    () => ({ settingsTabs, customerPanels, userHref, theme: hostTheme }),
    [settingsTabs, customerPanels, userHref, hostTheme]
  )
  const basePath = props.basePath ?? "/"
  const value = useMemo<AdminContextValue>(
    () => ({ host, services, activeMerchant, basePath }),
    [host, services, activeMerchant, basePath]
  )
  const ui = useMemo(
    () => ({ namespace, messages: props.messages }),
    [namespace, props.messages]
  )
  return (
    <AdminUIContext.Provider value={ui}>
      <AdminContext.Provider value={value}>
        <QueryClientProvider client={queryClient}>
          <AdminRouter basePath={basePath} navigation={props.navigation}>
            <PortalContext.Provider value={portal}>
              <ConfirmProvider>{props.children}</ConfirmProvider>
              <div
                ref={setPortal}
                className="orba"
                data-orba-theme={theme}
                style={appearanceStyle(props.appearance, "orba")}
              >
                <Toaster />
              </div>
            </PortalContext.Provider>
          </AdminRouter>
        </QueryClientProvider>
      </AdminContext.Provider>
    </AdminUIContext.Provider>
  )
}

/** The billing page at the location, once the caller's access is known. */
export const BillingAdminPages = memo(function BillingAdminPages() {
  const { pathname } = useLocation()
  const { host, services, activeMerchant } = useAdminContext()
  const permission = useQuery(services.adminQueries.access())
  // The page's code loads beside the access read.
  useEffect(() => preloadAdminPage(pathname), [pathname])
  if (permission.isPending) return <PageSkeleton path={pathname} />
  if (permission.error)
    return (
      <div role="alert" className="p-6">
        <p>{errorText(permission.error).text}</p>
        <button type="button" onClick={() => void permission.refetch()}>
          <AdminMessage id="Try again" />
        </button>
      </div>
    )
  const access = permission.data
  if (
    activeMerchant.id &&
    access.scope_id &&
    activeMerchant.id !== access.scope_id
  )
    return (
      <p role="alert" className="p-6">
        <AdminMessage id="The authenticated connection is bound to another merchant. Update the host connection before opening this merchant." />
      </p>
    )
  const hostSettings =
    (host.settingsTabs?.length ?? 0) > 0 &&
    (pathname === "/settings" || pathname === "/")
  // A page that does not exist says so, whatever the caller may open.
  const area = matchAdminRoute(pathname) ? areaOf(pathname, access) : null
  if ((!hasAnyArea(access) && !hostSettings) || area?.allowed === false)
    return <NoAccess area={area?.name} />
  // A switch remounts the merchant's pages: nothing of the previous
  // merchant's survives it.
  return (
    <Fragment key={activeMerchant.id || activeMerchant.slug}>
      <PageBoundary pathname={pathname}>
        <AdminPages />
      </PageBoundary>
    </Fragment>
  )
})

/** The incidents bell, for the host shell's top bar. */
export function BillingNotifications() {
  const merchantConfig = useMerchantConfig()
  return merchantConfig ? <NotificationBell /> : null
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

/** A billing page's placeholders, beneath the host's shell, while its host connects. */
export function BillingPageSkeleton(
  props: Pick<BillingAdminProps, "appearance" | "className" | "language"> & {
    path?: string
  }
) {
  const theme = useAdminTheme(props.appearance?.theme)
  const path = props.path || "/"
  useEffect(() => preloadAdminPage(path), [path])
  return (
    <div
      lang={props.language ?? "en"}
      className={["orba", props.className].filter(Boolean).join(" ")}
      data-orba-theme={theme}
      style={appearanceStyle(props.appearance, "orba")}
    >
      <PageSkeleton path={path} />
    </div>
  )
}

// areaOf is the console area a merchant page belongs to, and whether the
// caller may use it; Settings belongs to none (its tabs check their own).
function areaOf(
  pathname: string,
  access: AdminAccess
): { name: string; allowed: boolean } | null {
  const under = (prefix: string) =>
    pathname === prefix || pathname.startsWith(prefix + "/")
  if (under("/payments/health"))
    return { name: "payment health", allowed: access.metrics === true }
  if (["/customers", "/subscriptions", "/payments", "/invoices", "/checkout-sessions"].some(under))
    return {
      name: "customer support",
      allowed: access.admin === "read" || access.admin === "update",
    }
  // Pending actions (/ops/pending-actions, alias /ops/forecast) uses pending_actions access, not merchant_config.
  if (under("/ops/pending-actions") || under("/ops/forecast"))
    return {
      name: "pending actions",
      allowed:
        access.pending_actions === "read" ||
        access.pending_actions === "update",
    }
  if (under("/ops"))
    return {
      name: "merchant configuration",
      allowed:
        access.merchant_config === "read" ||
        access.merchant_config === "update",
    }
  if (under("/catalog"))
    return {
      name: "the catalog",
      allowed: access.catalog === "read" || access.catalog === "update",
    }
  return null
}

class Boundary extends Component<{ children: ReactNode }, { error?: unknown }> {
  state: { error?: unknown } = {}
  static getDerivedStateFromError(error: unknown) {
    return { error }
  }
  render() {
    return this.state.error ? (
      <RouteError error={this.state.error} />
    ) : (
      this.props.children
    )
  }
}
function PageBoundary({
  pathname,
  children,
}: {
  pathname: string
  children: ReactNode
}) {
  return <Boundary key={pathname}>{children}</Boundary>
}
