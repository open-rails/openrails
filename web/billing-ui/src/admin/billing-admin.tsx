import { AdminUIContext, PortalContext } from "./ui-context"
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
import { appearanceStyle } from "#orck/react"
import type { AdminAccess } from "#orck/wire"
import {
  AdminContext,
  createAdminServices,
  useAdminContext,
  type AdminContextValue,
} from "./context"
import { AdminRouter, useLocation } from "./router"
import {
  AdminPages,
  WARM_ADMIN_ROUTES,
  matchAdminRoute,
  preloadAdminPage,
} from "./routes"
import { ConfirmProvider } from "./components/confirm"
import { NoAccess } from "./components/no-access"
import { PageSkeleton } from "./components/page-skeleton"
import { StandaloneNavBar } from "./components/standalone-nav-bar"
import { Toaster } from "./components/ui/sonner"
import { RouteError } from "./components/route-error"
import { hasAnyArea, isDeploymentOnly } from "./lib/capabilities"
import { evictMerchantQueries } from "./lib/environment"
import { createAdminQueryClient } from "./lib/query-client"
import { errorText } from "./lib/error-text"
import type { BillingAdminMerchant, BillingAdminProps } from "./types"
import { useAdminTheme } from "./theme"

export { BillingNotifications } from "./components/notification-bell"
export { useBillingNav } from "./navigation"

const merchantFrom = (
  merchant: string | BillingAdminMerchant
): BillingAdminMerchant =>
  typeof merchant === "string" ? { id: merchant, slug: merchant } : merchant

/**
 * Drop-in staff billing administration at `basePath`. Renders a compact
 * built-in billing navigation bar (permission-filtered links + incident bell)
 * above `<BillingAdminPages />` by default (`navigationChrome="bar"`). Pass
 * `navigationChrome="none"` for content-only rendering, or lift
 * `<BillingAdminProvider>` above your own shell (`<AdminShell>` or custom
 * sidebar) and render `<BillingAdminPages />` directly.
 */
export function BillingAdmin(props: BillingAdminProps) {
  const { className, style, navigationChrome = "bar", ...providerProps } = props
  const theme = useAdminTheme(props.appearance?.theme)
  return (
    <BillingAdminProvider {...providerProps}>
      <div
        lang={props.language ?? "en"}
        className={["orba", className].filter(Boolean).join(" ")}
        data-orba-theme={theme}
        style={{ ...appearanceStyle(props.appearance, "orba"), ...style }}
      >
        {navigationChrome !== "none" && <StandaloneNavBar />}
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
  props: Omit<BillingAdminProps, "className" | "style" | "navigationChrome"> & {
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
  props: Omit<BillingAdminProps, "className" | "style" | "navigationChrome"> & {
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
  const guardRef = useRef(props.guard)
  useLayoutEffect(() => {
    guardRef.current = props.guard
  }, [props.guard])
  const getGuard = useCallback(() => guardRef.current, [])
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
        getGuard,
        merchant: activeMerchant,
        exchange: props.exchange,
      }),
    [
      isCurrent,
      getGuard,
      namespace,
      props.baseUrl,
      props.auth,
      props.exchange,
      activeMerchant,
    ]
  )
  // Evict stale queries for the previous merchant when switching books (e.g. live <-> test).
  const previousQueryRoot = useRef<readonly string[] | null>(null)
  useEffect(() => {
    const currentRoot = services.queryRoot()
    evictMerchantQueries(queryClient, previousQueryRoot.current, currentRoot)
    previousQueryRoot.current = currentRoot
  }, [queryClient, services])
  // The host's read of the caller's access at this merchant is the first:
  // seeded before any page asks (as hydration does), it is not read again.
  const { access } = props
  useMemo(() => {
    if (
      access &&
      (!activeMerchant.id ||
        !access.scope_id ||
        access.scope_id === activeMerchant.id)
    )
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
  const ui = useMemo(() => ({ namespace }), [namespace])
  return (
    <AdminUIContext.Provider value={ui}>
      <AdminContext.Provider value={value}>
        <QueryClientProvider client={queryClient}>
          <AdminRouter
            basePath={basePath}
            navigation={props.navigation}
            onPreload={preloadAdminPage}
          >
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
  // Warm top sidebar route chunks once idle so subsequent clicks are instant.
  const grantedAccess = permission.data
  const hasHostSettings = (host.settingsTabs?.length ?? 0) > 0
  useEffect(() => {
    if (!grantedAccess) return
    const warm = () => {
      for (const route of WARM_ADMIN_ROUTES) {
        if (route === "/" && !grantedAccess.metrics) continue
        if (
          route === "/settings" &&
          grantedAccess.merchant_config === "none" &&
          !hasHostSettings
        )
          continue
        const routeArea = areaOf(route, grantedAccess)
        if (routeArea?.allowed === false) continue
        preloadAdminPage(route)
      }
    }
    if (typeof window.requestIdleCallback === "function") {
      const id = window.requestIdleCallback(warm, { timeout: 2000 })
      return () => window.cancelIdleCallback(id)
    }
    const timer = window.setTimeout(warm, 1500)
    return () => window.clearTimeout(timer)
  }, [grantedAccess, hasHostSettings])
  if (permission.isPending) return <PageSkeleton path={pathname} />
  if (permission.error)
    return (
      <div role="alert" className="p-6">
        <p>{errorText(permission.error).text}</p>
        <button type="button" onClick={() => void permission.refetch()}>
          Try again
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
        The authenticated connection is bound to another merchant. Update the
        host connection before opening this merchant.
      </p>
    )
  const hostSettings =
    (host.settingsTabs?.length ?? 0) > 0 &&
    (pathname === "/settings" || pathname === "/")
  // Without a merchant, a root operator opens only the deployment's own
  // incidents.
  const deploymentOnly = isDeploymentOnly(access, activeMerchant.id)
  // A page that does not exist says so, whatever the caller may open.
  const area = !matchAdminRoute(pathname)
    ? null
    : deploymentOnly
      ? {
          name: areaOf(pathname, access)?.name,
          allowed: /^\/ops\/incidents(\/|$)/.test(pathname),
        }
      : areaOf(pathname, access)
  if (
    (!deploymentOnly && !hasAnyArea(access) && !hostSettings) ||
    area?.allowed === false
  )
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
export function areaOf(
  pathname: string,
  access: AdminAccess
): { name: string; allowed: boolean } | null {
  const under = (prefix: string) =>
    pathname === prefix || pathname.startsWith(prefix + "/")
  if (under("/payments/health"))
    return { name: "payment health", allowed: access.metrics === true }
  if (
    [
      "/customers",
      "/subscriptions",
      "/payments",
      "/invoices",
      "/checkout-sessions",
    ].some(under)
  )
    return {
      name: "customer support",
      allowed: access.admin === "read" || access.admin === "update",
    }
  // Duplicate Resolutions (/ops/duplicate-resolutions) uses admin (customer support) access.
  if (under("/ops/duplicate-resolutions"))
    return {
      name: "customer support",
      allowed: access.admin === "read" || access.admin === "update",
    }
  // Provider Outbox (/ops/pending-actions) uses pending_actions access, not merchant_config.
  if (under("/ops/pending-actions"))
    return {
      name: "the provider outbox",
      allowed:
        access.pending_actions === "read" ||
        access.pending_actions === "update",
    }
  if (under("/ops") || under("/data"))
    return {
      name: "merchant configuration",
      allowed:
        access.merchant_config === "read" ||
        access.merchant_config === "update",
    }
  if (under("/settings/psps") || under("/settings/tax"))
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

class Boundary extends Component<
  { pathname: string; children: ReactNode },
  { hasError: boolean; error?: unknown }
> {
  state: { hasError: boolean; error?: unknown } = { hasError: false }
  static getDerivedStateFromError(error: unknown) {
    return { hasError: true, error }
  }
  componentDidUpdate(prevProps: { pathname: string }) {
    if (prevProps.pathname !== this.props.pathname && this.state.hasError) {
      this.setState({ hasError: false, error: undefined })
    }
  }
  render() {
    return this.state.hasError ? (
      <RouteError error={this.state.error} />
    ) : (
      this.props.children
    )
  }
}
export function PageBoundary({
  pathname,
  children,
}: {
  pathname: string
  children: ReactNode
}) {
  return <Boundary pathname={pathname}>{children}</Boundary>
}
