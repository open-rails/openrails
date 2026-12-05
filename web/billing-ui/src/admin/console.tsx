import { useEffect, useMemo, type ReactNode } from "react"
import {
  SignInPanel,
  StepUpProvider,
  useStepUpGuard,
  type StepUpProviderProps,
} from "@openrails/auth-ui"
import { useAuth, useAuthClient, useSession } from "@openrails/auth-ui/react"
import {
  AuthAdmin,
  useGroupAdminAccess,
  useHistoryNavigation,
  useUsersAdminAccess,
  type AdminNavigation,
  type AuthAdminProps,
} from "@openrails/auth-ui/admin"
import {
  BillingAdminPages,
  BillingAdminProvider,
  BillingNotifications,
  BillingPageSkeleton,
  useBillingNav,
} from "./billing-admin"
import {
  AdminShell,
  type AdminNavSection,
  type AdminShellProps,
} from "./shell/admin-shell"
import {
  BillingCustomerSummary,
  loadBillingConfirmWarnings,
  useBillingAdminAccess,
} from "./summary"
import type { BillingAdminMerchant, BillingAdminProps } from "./types"

export interface AdminConsoleProps {
  /** The auth service's JSON API mount, e.g. `/auth/v1`. */
  authBaseUrl: string
  /** The engine's API prefix, including /v1. */
  billingBaseUrl: string
  merchant?: string | BillingAdminMerchant
  /** Where the console is mounted. Default `/admin`. */
  basePath?: string
  /** The host router; the history API without one. */
  navigation?: AdminNavigation
  /** The host's sign-in page, opened with `?return_to=`; the built-in sign-in panel without one. */
  signInPath?: string
  appearance?: BillingAdminProps["appearance"]
  /** Account admin language; billing administration is English. */
  language?: string
  /** The user directory's options: tenant, entitlements, languages, and the host's own panels and warnings after billing's. */
  users?: Exclude<AuthAdminProps["users"], false | undefined>
  /** Resolves the linked Solana wallet's signer for a wallet step-up. */
  acquireSolanaSigner?: StepUpProviderProps["acquireSolanaSigner"]
  className?: string
}

/**
 * The staff console: account administration at `basePath` (users,
 * members, roles, credentials) and billing administration at
 * `basePath/billing`, each shown only to whoever holds its permissions. Users
 * carry their billing summary and a subscription warning before a ban or
 * delete; sensitive account writes step up through the console's dialog. Render it
 * inside the host's `AuthProvider`. Every request is authorized by its API.
 */
export function AdminConsole(props: AdminConsoleProps) {
  const session = useSession()
  const history = useHistoryNavigation()
  const navigation = props.navigation ?? history
  let body: ReactNode
  if (session.status === "loading") body = <Status>Loading…</Status>
  else if (session.status !== "authenticated")
    body = props.signInPath ? (
      <SignInRedirect path={props.signInPath} navigation={navigation} />
    ) : (
      <div
        style={{
          display: "flex",
          justifyContent: "center",
          padding: "2.5rem 0",
        }}
      >
        <SignInPanel />
      </div>
    )
  else
    body = (
      <StepUpProvider
        key={session.userId}
        acquireSolanaSigner={props.acquireSolanaSigner}
      >
        <Console {...props} navigation={navigation} />
      </StepUpProvider>
    )
  return (
    <div className={props.className} data-openrails-admin-console="">
      {body}
    </div>
  )
}

function SignInRedirect({
  path,
  navigation,
}: {
  path: string
  navigation: AdminNavigation
}) {
  const here = navigation.pathname + navigation.search
  useEffect(() => {
    // A full load: the sign-in page is the host's, outside this console's router.
    window.location.assign(`${path}?return_to=${encodeURIComponent(here)}`)
  }, [path, here])
  return <Status>Signing in…</Status>
}

const trimSlashes = (s: string) => s.replace(/^\/+|\/+$/g, "")

function Console({
  authBaseUrl,
  billingBaseUrl,
  merchant,
  basePath = "/admin",
  navigation,
  appearance,
  language,
  users: host = {},
}: AdminConsoleProps & { navigation: AdminNavigation }) {
  const auth = useAuthClient()
  const { user, signOut } = useAuth()
  const guard = useStepUpGuard()
  const users = useUsersAdminAccess({
    auth,
    baseUrl: authBaseUrl,
    tenantId: host.tenantId,
  })
  const root = useGroupAdminAccess({
    auth,
    baseUrl: authBaseUrl,
    group: "root",
  })
  const billing = useBillingAdminAccess({
    baseUrl: billingBaseUrl,
    auth,
    merchant,
  })
  const base = `/${trimSlashes(basePath)}`
  // Stable, so a render of this console changes nothing BillingAdmin reads.
  const readsUsers = users.users.read
  const userHref = useMemo(
    () =>
      readsUsers
        ? (id: string) => `${base}/users/${encodeURIComponent(id)}`
        : undefined,
    [readsUsers, base]
  )
  const inside = navigation.pathname.startsWith(`${base}/`)
    ? trimSlashes(navigation.pathname.slice(base.length))
    : ""
  const onBilling = inside === "billing" || inside.startsWith("billing/")
  const accounts = users.any || root.any
  const grant = billing.data
  const customers = !!grant && grant.admin !== "none"
  const billable =
    !!grant &&
    (customers ||
      grant.catalog !== "none" ||
      grant.merchant_config !== "none" ||
      grant.metrics)
  const checking =
    users.status === "loading" || root.status === "loading" || billing.isPending
  const landing = !checking && !accounts && billable && !onBilling
  useEffect(() => {
    if (landing) navigation.navigate(`${base}/billing`, { replace: true })
  }, [landing, navigation, base])

  if (checking)
    return (
      <AdminShell
        navigation={navigation}
        sections={[]}
        loading
        appearance={appearance}
      >
        {onBilling && <BillingPageSkeleton appearance={appearance} />}
      </AdminShell>
    )
  if (!accounts && !billable) {
    const failed = users.error ?? root.error ?? billing.error
    return (
      <Status>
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
                users.reload()
                root.reload()
                billing.refetch()
              }}
            >
              Try again
            </button>
          </>
        )}
      </Status>
    )
  }
  const connection = { baseUrl: billingBaseUrl, auth, merchant }
  const content =
    onBilling || !accounts ? (
      billable && <BillingAdminPages />
    ) : (
      <AuthAdmin
        auth={auth}
        baseUrl={authBaseUrl}
        basePath={base}
        navigation={navigation}
        guard={guard}
        appearance={{ theme: appearance?.theme ?? "inherit" }}
        language={language}
        users={
          customers
            ? {
                ...host,
                userPanels: (user) => (
                  <>
                    <BillingCustomerSummary
                      {...connection}
                      key={user.id}
                      customer={user.id}
                      appearance={appearance}
                      href={`${base}/billing/customers/${encodeURIComponent(user.id)}`}
                    />
                    {host.userPanels?.(user)}
                  </>
                ),
                confirmWarnings: async (user, action) => {
                  const [billed, own] = await Promise.all([
                    loadBillingConfirmWarnings({
                      ...connection,
                      customer: user.id,
                    }),
                    host.confirmWarnings?.(user, action),
                  ])
                  return [...billed, ...(own == null ? [] : [own].flat())]
                },
              }
            : host
        }
      />
    )
  const shell = {
    navigation,
    merchant: merchant === undefined ? undefined : merchantOf(merchant),
    account: {
      name: user?.username || user?.email || "Account",
      detail: user?.username ? (user.email ?? undefined) : undefined,
      onSignOut: () => void signOut(),
    },
    appearance,
    accounts: accounts
      ? { label: "Accounts", items: [{ title: "Accounts", href: base }] }
      : null,
  }
  if (!billable)
    return (
      <AdminShell {...shell} sections={shell.accounts ? [shell.accounts] : []}>
        {content}
      </AdminShell>
    )
  return (
    <BillingAdminProvider
      {...connection}
      access={grant}
      basePath={`${base}/billing`}
      navigation={navigation}
      userHref={userHref}
      appearance={appearance}
    >
      <BillingShell {...shell}>{content}</BillingShell>
    </BillingAdminProvider>
  )
}

const merchantOf = (merchant: string | BillingAdminMerchant) =>
  typeof merchant === "string" ? { id: merchant, slug: merchant } : merchant

// BillingShell is the shell with billing's pages and bell.
function BillingShell({
  accounts,
  children,
  ...shell
}: Omit<AdminShellProps, "sections"> & {
  accounts: AdminNavSection | null
}) {
  const billing = useBillingNav()
  const sections = [
    ...(accounts ? [accounts] : []),
    ...(billing
      ? [
          { label: "Billing", items: billing.items },
          { label: "Settings", items: [billing.settings] },
        ]
      : []),
  ]
  return (
    <AdminShell
      {...shell}
      sections={sections}
      loading={!billing}
      actions={<BillingNotifications />}
    >
      {children}
    </AdminShell>
  )
}

function Status({ children }: { children: ReactNode }) {
  return (
    <p role="status" style={{ padding: "1.5rem" }}>
      {children}
    </p>
  )
}
