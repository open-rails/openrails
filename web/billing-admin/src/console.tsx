import {
  startTransition,
  useEffect,
  useMemo,
  useState,
  type ReactNode,
} from "react"
import type { QueryClient } from "@tanstack/react-query"
import { appearanceStyle } from "@openrails/billing-ui/react"
import type { AdminAccess, Customer } from "@openrails/billing-ui/wire"
import { useAdminTheme } from "./theme"
import {
  BillingAdminPages,
  BillingAdminProvider,
  BillingNotifications,
  BillingPageSkeleton,
  useBillingNav,
} from "./billing-admin"
import { useAdminContext } from "./context"
import { useAccess } from "./lib/capabilities"
import {
  AdminShell,
  type AdminNavItem,
  type AdminNavSection,
  type AdminShellAccount,
  type AdminShellProps,
} from "./shell/admin-shell"
import {
  BillingCustomerSummary,
  loadBillingConfirmWarnings,
  useBillingAdminAccess,
} from "./summary"
import type {
  BillingAdminAuth,
  BillingAdminMerchant,
  BillingAdminNavigation,
  BillingAdminProps,
  BillingAdminResource,
  BillingAdminSettingsTab,
} from "./types"

const getHistoryLocation = () =>
  typeof window === "undefined"
    ? "/"
    : window.location.pathname + window.location.search

/**
 * Browser History API adapter for `BillingAdminNavigation`. Hosts without a
 * client-side router can rely on this default (used automatically by
 * `AdminConsole` when `navigation` is omitted).
 */
export function useHistoryNavigation(): BillingAdminNavigation {
  const [location, setLocation] = useState(getHistoryLocation)
  useEffect(() => {
    const sync = () => {
      const next = getHistoryLocation()
      startTransition(() => {
        setLocation((prev) => (prev === next ? prev : next))
      })
    }
    sync()
    window.addEventListener("popstate", sync)
    return () => window.removeEventListener("popstate", sync)
  }, [])
  return useMemo<BillingAdminNavigation>(() => {
    const origin =
      typeof window === "undefined" ? "http://localhost" : window.location.origin
    const url = new URL(location, origin)
    return {
      pathname: url.pathname,
      search: url.search,
      navigate(to, options) {
        if (typeof window === "undefined") return
        window.history[options?.replace ? "replaceState" : "pushState"](
          null,
          "",
          to
        )
        window.dispatchEvent(new PopStateEvent("popstate"))
      },
    }
  }, [location])
}

/** Optional host session state passed into `AdminConsole`. */
export interface AdminConsoleSession {
  status: "loading" | "authenticated" | "unauthenticated"
  /** Signed-in person shown in the shell's profile menu. */
  account?: AdminShellAccount
}

/** Billing helpers passed to a host-provided accounts administration section. */
export interface AdminConsoleBillingContext {
  /** Whether the signed-in caller holds customer billing read access. */
  hasCustomerAccess: boolean
  /** Mounted billing base path (e.g. `/admin/billing`). */
  billingBasePath: string
  /** Link to a customer's billing detail page. */
  customerHref(customerId: string): string
  /** Renders a bounded billing summary card for a customer. */
  renderCustomerSummary(customerId: string): ReactNode
  /** Loads advisory subscription warnings before banning or deleting an account. */
  loadConfirmWarnings(
    customerId: string,
    signal?: AbortSignal
  ): Promise<string[]>
}

/**
 * Optional host-provided accounts administration section (for example AuthKit's
 * `<AuthAdmin>` or any custom user directory). Plugged into `AdminConsole`
 * without coupling `@openrails/billing-admin` to a specific auth library.
 */
export interface AdminConsoleAccountsSection {
  /** Whether the signed-in caller may view the accounts section. */
  allowed: boolean
  /** True while the host is checking accounts permissions. */
  loading?: boolean
  /** Error encountered while checking accounts permissions. */
  error?: Error | null
  /** Retries the host's accounts permission check. */
  reload?(): void
  /** Sidebar section label. Default `"Accounts"`. */
  label?: string
  /** Sidebar items. Defaults to one entry pointing at `basePath`. */
  items?: AdminNavItem[]
  /** Link from a billing customer page back to the host's user page. */
  userHref?: (id: string) => string
  /** Renders the host's accounts administration UI at `basePath`. */
  render(context: {
    basePath: string
    navigation: BillingAdminNavigation
    billing: AdminConsoleBillingContext
  }): ReactNode
}

export interface AdminConsoleProps {
  /** The engine's API prefix, including `/v1`. */
  billingBaseUrl: string
  /** The host's authenticated transport. Tokens remain with the host. */
  auth: BillingAdminAuth
  merchant?: string | BillingAdminMerchant
  merchants?: BillingAdminMerchant[]
  onMerchantChange?(merchant: BillingAdminMerchant): void
  newMerchantHref?: string
  /** The standalone server's resource; each selected merchant supplies group. */
  exchange?: Omit<BillingAdminResource, "group">
  /** Pre-loaded billing access; skips the initial `GET /v1/access` read. */
  access?: AdminAccess
  /** Where the console is mounted. Default `/admin`. */
  basePath?: string
  /** The host router; uses the browser History API when omitted. */
  navigation?: BillingAdminNavigation
  /**
   * Optional session state from the host's auth layer. Omit when the host only
   * mounts `AdminConsole` for an already-authenticated staff member.
   */
  session?: AdminConsoleSession
  /** Signed-in account shown in the shell's profile menu (overrides `session.account`). */
  account?: AdminShellAccount
  /**
   * The host's sign-in page, opened with `?return_to=` when `session.status` is
   * `"unauthenticated"` and `renderSignIn` is omitted.
   */
  signInPath?: string
  /**
   * Renders a sign-in view when `session.status === "unauthenticated"` (for
   * example AuthKit's `<SignInPanel />`).
   */
  renderSignIn?: (context: { navigation: BillingAdminNavigation }) => ReactNode
  /** Optional host-provided accounts administration section (e.g. AuthKit's `<AuthAdmin>`). */
  accounts?: AdminConsoleAccountsSection
  /** Optional extra sidebar sections rendered alongside billing. */
  sections?: AdminNavSection[]
  /** Optional extra top-bar controls rendered beside the notifications bell. */
  actions?: ReactNode
  onThemeChange?(theme: "light" | "dark"): void
  settingsTabs?: BillingAdminSettingsTab[]
  customerPanels?: (customer: Customer) => ReactNode
  userHref?: (id: string) => string
  appearance?: BillingAdminProps["appearance"]
  queryClient?: QueryClient
  language?: string
  messages?: Record<string, string>
  className?: string
}

/**
 * The staff console shell: combines billing administration at
 * `basePath/billing` with an optional host-provided accounts administration
 * section at `basePath` and optional host session/sign-in controls. Every API
 * request is authorized by the server via the host-supplied `auth` transport.
 */
export function AdminConsole(props: AdminConsoleProps) {
  const history = useHistoryNavigation()
  const navigation = props.navigation ?? history
  const status = props.session?.status ?? "authenticated"

  let body: ReactNode
  if (status === "loading") {
    body = <Status appearance={props.appearance}>Loading…</Status>
  } else if (status !== "authenticated") {
    if (props.renderSignIn) {
      body = props.renderSignIn({ navigation })
    } else if (props.signInPath) {
      body = (
        <SignInRedirect
          path={props.signInPath}
          navigation={navigation}
          appearance={props.appearance}
        />
      )
    } else {
      body = <Status appearance={props.appearance}>Sign in required.</Status>
    }
  } else {
    body = <Console {...props} navigation={navigation} />
  }

  return (
    <div className={props.className} data-openrails-admin-console="">
      {body}
    </div>
  )
}

function SignInRedirect({
  path,
  navigation,
  appearance,
}: {
  path: string
  navigation: BillingAdminNavigation
  appearance?: BillingAdminProps["appearance"]
}) {
  const here = navigation.pathname + navigation.search
  useEffect(() => {
    // A full load: the sign-in page is the host's, outside this console's router.
    window.location.assign(`${path}?return_to=${encodeURIComponent(here)}`)
  }, [path, here])
  return <Status appearance={appearance}>Signing in…</Status>
}

const trimSlashes = (s: string) => s.replace(/^\/+|\/+$/g, "")

function Console({
  billingBaseUrl,
  auth,
  merchant,
  merchants,
  onMerchantChange,
  newMerchantHref,
  exchange,
  access: providedAccess,
  basePath = "/admin",
  navigation,
  session,
  account: accountProp,
  accounts: accountsSection,
  sections: extraSections,
  actions: extraActions,
  onThemeChange,
  settingsTabs,
  customerPanels,
  userHref: userHrefProp,
  appearance,
  queryClient,
  language,
  messages,
}: AdminConsoleProps & { navigation: BillingAdminNavigation }) {
  const fetchedAccess = useBillingAdminAccess({
    baseUrl: billingBaseUrl,
    auth,
    merchant,
    exchange,
    enabled: !providedAccess,
  })
  const grant = providedAccess ?? fetchedAccess.data
  const billingPending = providedAccess ? false : fetchedAccess.isPending
  const billingError = providedAccess ? undefined : fetchedAccess.error

  const base = `/${trimSlashes(basePath)}`
  const billingBasePath = `${base}/billing`
  const inside = navigation.pathname.startsWith(`${base}/`)
    ? trimSlashes(navigation.pathname.slice(base.length))
    : ""
  const onBilling = inside === "billing" || inside.startsWith("billing/")

  const hasAccounts = !!accountsSection?.allowed
  const customers = !!grant && grant.admin !== "none"
  const billable =
    !!grant &&
    (customers ||
      grant.catalog !== "none" ||
      grant.merchant_config !== "none" ||
      grant.pending_actions !== "none" ||
      grant.metrics)
  const checking = !!accountsSection?.loading || billingPending
  const landing = !checking && !hasAccounts && billable && !onBilling

  useEffect(() => {
    if (landing) navigation.navigate(billingBasePath, { replace: true })
  }, [landing, navigation, billingBasePath])

  const connection = useMemo(
    () => ({ baseUrl: billingBaseUrl, auth, merchant, exchange }),
    [billingBaseUrl, auth, merchant, exchange]
  )

  const billingContext = useMemo<AdminConsoleBillingContext>(
    () => ({
      hasCustomerAccess: customers,
      billingBasePath,
      customerHref: (customerId: string) =>
        `${billingBasePath}/customers/${encodeURIComponent(customerId)}`,
      renderCustomerSummary: (customerId: string) => (
        <BillingCustomerSummary
          {...connection}
          key={customerId}
          customer={customerId}
          appearance={appearance}
          href={`${billingBasePath}/customers/${encodeURIComponent(customerId)}`}
        />
      ),
      loadConfirmWarnings: (customerId: string, signal?: AbortSignal) =>
        loadBillingConfirmWarnings({
          ...connection,
          customer: customerId,
          signal,
        }),
    }),
    [customers, billingBasePath, connection, appearance]
  )

  if (checking) {
    return (
      <AdminShell
        navigation={navigation}
        sections={[]}
        loading
        appearance={appearance}
        language={language}
      >
        {onBilling && <BillingPageSkeleton appearance={appearance} />}
      </AdminShell>
    )
  }

  if (!hasAccounts && !billable) {
    const failed = accountsSection?.error ?? billingError
    return (
      <Status appearance={appearance}>
        {failed
          ? "Your access could not be checked."
          : "You have no administrative access."}
        {failed && (
          <>
            {" "}
            <button
              type="button"
              className="underline underline-offset-4"
              onClick={() => {
                accountsSection?.reload?.()
                if (!providedAccess) fetchedAccess.refetch()
              }}
            >
              Try again
            </button>
          </>
        )}
      </Status>
    )
  }

  const content =
    onBilling || !hasAccounts
      ? billable && <BillingAdminPages />
      : accountsSection?.render({
          basePath: base,
          navigation,
          billing: billingContext,
        })

  const accountsNav: AdminNavSection | null = hasAccounts
    ? {
        label: accountsSection?.label ?? "Accounts",
        items: accountsSection?.items ?? [{ title: "Accounts", href: base }],
      }
    : null

  const shellProps: Omit<AdminShellProps, "sections" | "actions" | "children"> =
    {
      navigation,
      merchants,
      merchant: merchant === undefined ? undefined : merchantOf(merchant),
      onMerchantChange,
      newMerchantHref,
      account: accountProp ?? session?.account,
      onThemeChange,
      appearance,
      language,
    }

  if (!billable) {
    const sections = [
      ...(accountsNav ? [accountsNav] : []),
      ...(extraSections ?? []),
    ]
    return (
      <AdminShell {...shellProps} sections={sections} actions={extraActions}>
        {content}
      </AdminShell>
    )
  }

  return (
    <BillingAdminProvider
      {...connection}
      access={grant}
      basePath={billingBasePath}
      navigation={navigation}
      settingsTabs={settingsTabs}
      customerPanels={customerPanels}
      userHref={userHrefProp ?? accountsSection?.userHref}
      appearance={appearance}
      queryClient={queryClient}
      language={language}
      messages={messages}
    >
      <BillingShell
        {...shellProps}
        accounts={accountsNav}
        extraSections={extraSections ?? []}
        extraActions={extraActions}
      >
        {content}
      </BillingShell>
    </BillingAdminProvider>
  )
}

const merchantOf = (merchant: string | BillingAdminMerchant) =>
  typeof merchant === "string" ? { id: merchant, slug: merchant } : merchant

// BillingShell is the shell with billing's pages and bell.
function BillingShell({
  accounts,
  extraSections,
  extraActions,
  children,
  ...shell
}: Omit<AdminShellProps, "sections" | "actions"> & {
  accounts: AdminNavSection | null
  extraSections: AdminNavSection[]
  extraActions?: ReactNode
}) {
  const billing = useBillingNav()
  const { host } = useAdminContext()
  const access = useAccess()
  const showSettings =
    Boolean(billing?.settings) &&
    (access?.merchant_config === "read" ||
      access?.merchant_config === "update" ||
      (host.settingsTabs?.length ?? 0) > 0)
  const sections = [
    ...(accounts ? [accounts] : []),
    ...(billing
      ? [
          ...(billing.items.length > 0
            ? [{ label: "Billing", items: billing.items }]
            : []),
          ...(showSettings
            ? [{ label: "Settings", items: [billing.settings] }]
            : []),
        ]
      : []),
    ...extraSections,
  ]
  return (
    <AdminShell
      {...shell}
      sections={sections}
      loading={!billing}
      actions={
        <>
          {extraActions}
          <BillingNotifications />
        </>
      }
    >
      {children}
    </AdminShell>
  )
}

function Status({
  children,
  appearance,
}: {
  children: ReactNode
  appearance?: BillingAdminProps["appearance"]
}) {
  const theme = useAdminTheme(appearance?.theme)
  return (
    <div
      className="orba"
      data-orba-theme={theme}
      style={appearanceStyle(appearance, "orba")}
    >
      <p role="status" className="p-6 text-sm text-foreground">
        {children}
      </p>
    </div>
  )
}
