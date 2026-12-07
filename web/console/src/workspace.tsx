import {
  lazy,
  Suspense,
  useCallback,
  useEffect,
  useMemo,
  useState,
  type ReactNode,
} from "react"
import { Link, Route, Routes, useLocation, useNavigate, useParams } from "react-router-dom"
import { AuthUiProvider } from "@openrails/auth-ui/provider"
import { useGroupAdminAccess } from "@openrails/auth-ui/admin"
import {
  AdminShell,
  BillingAdminPages,
  BillingAdminProvider,
  BillingNotifications,
  useBillingAdminAccess,
  useBillingNav,
  type AdminAccess,
  type AdminNavSection,
  type AdminShellProps,
  type BillingAdminMerchant,
} from "@openrails/billing-admin"
import type { AuthClient } from "@openrails/auth-ui/client"
import { useIdentity } from "./lib/identity"
import { useMerchantDirectory } from "./lib/directory"
import { NewMerchantPage } from "./pages/new-merchant"
import { useOwnAccounts } from "./lib/own-accounts"
import { takeMerchantFromHash } from "./lib/merchant"
import { Redirect } from "./lib/redirect"
import {
  BILLING_APPEARANCE,
  ConsoleFrame,
  ConsoleLoading,
  PageLoading,
  useShellNavigation,
} from "./frame"
import type { BootstrapConfig } from "./config"

const requestedMerchant = takeMerchantFromHash()

// AuthKit's pages load when opened: the billing pages need none of them.
const AccessPage = lazy(() =>
  import("./pages/access").then((m) => ({ default: m.AccessPage }))
)
const ServerOperatorsPage = lazy(() =>
  import("./pages/server-operators").then((m) => ({
    default: m.ServerOperatorsPage,
  }))
)
const OperatorTelemetryPage = lazy(() =>
  import("./pages/operator-telemetry").then((m) => ({
    default: m.OperatorTelemetryPage,
  }))
)
const AccountPage = lazy(() =>
  import("./pages/account").then((m) => ({ default: m.AccountPage }))
)

export function MerchantWorkspace({
  config,
  auth,
  subject,
}: {
  config: BootstrapConfig
  auth: AuthClient
  subject: string
}) {
  const directory = useMerchantDirectory(auth, subject)
  const [selected, setSelected] = useState(
    () =>
      requestedMerchant ??
      sessionStorage.getItem(`openrails.console.merchant.${subject}`) ??
      ""
  )
  const merchants = directory.data?.merchants
  const merchant =
    merchants?.find((item) => item.id === selected) ?? merchants?.[0]
  const selectMerchant = useCallback(
    (id: string) => {
      sessionStorage.setItem(`openrails.console.merchant.${subject}`, id)
      setSelected(id)
    },
    [subject]
  )
  // Read once per merchant: the read that chose the Billing tab opens it.
  const billingAccess = useBillingAdminAccess({
    baseUrl: config.api_base_url,
    auth,
    merchant,
    exchange: config.exchange ?? undefined,
  })
  // Until the directory first answers the frame shows: it decides the group
  // whose access the tabs read.
  if (!directory.data) return <ConsoleLoading />
  const data = billingAccess.data
  const billing =
    !!data &&
    (data.admin === "read" ||
      data.admin === "update" ||
      data.catalog === "read" ||
      data.catalog === "update" ||
      data.merchant_config === "read" ||
      data.merchant_config === "update" ||
      data.pending_actions === "read" ||
      data.pending_actions === "update" ||
      data.metrics === true)
  const alert = directory.data.error ? (
    <div role="alert" className="console-empty">
      {directory.data.error.message}{" "}
      <button onClick={directory.retry}>Try again</button>
    </div>
  ) : billingAccess.error ? (
    <div role="alert" className="console-empty">
      {billingAccess.error.message}{" "}
      <button onClick={billingAccess.refetch}>Try again</button>
    </div>
  ) : null
  return (
    <Workspace
      config={config}
      auth={auth}
      merchant={merchant}
      merchants={directory.data.merchants}
      root={directory.data.root}
      selectMerchant={selectMerchant}
      merchantCreated={(created) => {
        selectMerchant(created.id)
        directory.retry()
      }}
      billing={billing}
      billingAccess={data}
      loading={directory.pending || billingAccess.isPending}
      alert={alert}
    />
  )
}

interface WorkspaceProps {
  config: BootstrapConfig
  auth: AuthClient
  merchant?: BillingAdminMerchant
  merchants: BillingAdminMerchant[]
  root: boolean
  selectMerchant(id: string): void
  merchantCreated(merchant: BillingAdminMerchant): void
  billing: boolean
  billingAccess?: AdminAccess
  loading: boolean
  alert: ReactNode
}

function Workspace({
  config,
  auth,
  merchant,
  merchants,
  root,
  selectMerchant,
  merchantCreated,
  billing,
  billingAccess,
  loading,
  alert,
}: WorkspaceProps) {
  const identity = useIdentity()
  // The Team is the merchant's; the server's own people are under Server.
  const group = merchant?.id ?? "root"
  const access = useGroupAdminAccess({
    auth,
    baseUrl: config.auth_base_url,
    group,
  })
  const navigation = useShellNavigation()
  const [theme, setTheme] = useState<"light" | "dark">("light")
  const onMerchantChange = useCallback(
    (item: BillingAdminMerchant) => selectMerchant(item.id),
    [selectMerchant]
  )
  const hasAccess = !!merchant && !!access?.any
  // Operators manage operators where the server runs its own accounts.
  const ownAccounts = useOwnAccounts()
  const operators = root && ownAccounts.team
  const initial = billing ? "/billing" : hasAccess ? "/access" : "/account"
  const user = identity.user
  const shell = {
    navigation,
    merchants,
    merchant,
    onMerchantChange,
    newMerchantHref: root ? "/admin/merchants/new" : undefined,
    account: {
      name: user?.username || user?.email || "Account",
      detail: user?.username ? user.email : undefined,
      settingsHref: "/admin/account",
      onSignOut: () => void identity.signOut(),
    },
    onThemeChange: setTheme,
    appearance: BILLING_APPEARANCE,
  }
  // The merchant's people and keys. A person holds one preset role.
  const teamSection: AdminNavSection = {
    label: "Team",
    items: hasAccess
      ? [
          access.members.read || access.invite
            ? { title: "People", href: "/admin/access/members" }
            : null,
          access.credentials.read
            ? { title: "API keys", href: "/admin/access/keys" }
            : null,
          access.credentials.read
            ? { title: "Signing keys", href: "/admin/access/applications" }
            : null,
        ].filter((item) => item !== null)
      : [],
  }
  // What runs the server itself, for its operators alone: its own people,
  // operator telemetry, and adding a merchant.
  const serverSection: AdminNavSection = {
    label: "Server",
    items: root
      ? [
          ...(operators
            ? [{ title: "Server operators", href: "/admin/server/operators" }]
            : []),
          { title: "Operator telemetry", href: "/admin/server/telemetry" },
          { title: "Add a merchant", href: "/admin/merchants/new" },
        ]
      : [],
  }
  const authUiAppearance = useMemo(() => ({ theme }), [theme])
  const pages = (
    <AuthUiProvider appearance={authUiAppearance}>
      {alert}
      <Suspense fallback={<PageLoading />}>
        <Routes>
          <Route
            index
            element={
              loading || access?.status === "loading" ? (
                <PageLoading />
              ) : (
                <Redirect to={initial} />
              )
            }
          />
          <Route
            path="billing/*"
            element={
              loading ? (
                <PageLoading />
              ) : billing && merchant ? (
                <BillingAdminPages />
              ) : (
                <p className="console-empty">
                  No billing access. Choose a merchant where you hold a billing
                  role.
                </p>
              )
            }
          />
          <Route
            path="access/*"
            element={
              merchant && access ? (
                <AccessPage
                  auth={auth}
                  baseUrl={config.auth_base_url}
                  group={merchant.id}
                  access={access}
                  navigation={navigation}
                />
              ) : (
                <p className="console-empty">Choose a merchant first.</p>
              )
            }
          />
          <Route
            path="server/operators/*"
            element={
              operators ? (
                <ServerOperatorsPage
                  auth={auth}
                  baseUrl={config.auth_base_url}
                  navigation={navigation}
                />
              ) : (
                <p className="console-empty">
                  Only this server's operators see its operators.
                </p>
              )
            }
          />
          <Route
            path="server/telemetry"
            element={
              loading ? (
                <PageLoading />
              ) : root ? (
                <OperatorTelemetryPage
                  auth={auth}
                  config={config}
                  merchant={merchant}
                  onSelectMerchant={selectMerchant}
                />
              ) : (
                <p className="console-empty">
                  Only this server's operators see operator telemetry.
                </p>
              )
            }
          />
          <Route
            path="merchants/:merchantId/billing/*"
            element={
              <MerchantBillingRedirect selectMerchant={selectMerchant} />
            }
          />
          <Route
            path="merchants/new"
            element={
              loading ? (
                <PageLoading />
              ) : (
                <NewMerchantPage
                  auth={auth}
                  apiBaseURL={config.api_base_url}
                  root={root}
                  onCreated={merchantCreated}
                />
              )
            }
          />
          {/* The first run's second step, after the owner's setup: only
              while the directory is empty. */}
          <Route
            path="setup/merchant"
            element={
              loading ? (
                <PageLoading />
              ) : root && merchants.length === 0 ? (
                <NewMerchantPage
                  auth={auth}
                  apiBaseURL={config.api_base_url}
                  root={root}
                  firstRun
                  onCreated={merchantCreated}
                />
              ) : (
                <Redirect to="/" />
              )
            }
          />
          <Route path="account" element={<AccountPage />} />
          <Route
            path="*"
            element={
              <p className="console-empty">
                That console page does not exist.{" "}
                <Link to="/">Open the console</Link>
              </p>
            }
          />
        </Routes>
      </Suspense>
    </AuthUiProvider>
  )
  return (
    <ConsoleFrame theme={theme}>
      {billing && merchant && !loading ? (
        <BillingAdminProvider
          baseUrl={config.api_base_url}
          auth={auth}
          merchant={merchant}
          basePath="/admin/billing"
          navigation={navigation}
          exchange={config.exchange ?? undefined}
          access={billingAccess}
          appearance={BILLING_APPEARANCE}
        >
          <BillingShell {...shell} team={teamSection} server={serverSection}>
            {pages}
          </BillingShell>
        </BillingAdminProvider>
      ) : (
        <AdminShell
          {...shell}
          loading={loading}
          sections={loading ? [] : sections(teamSection, serverSection)}
        >
          {pages}
        </AdminShell>
      )}
    </ConsoleFrame>
  )
}

// MerchantBillingRedirect switches to the target merchant and opens its
// billing page (for cross-merchant deep links such as
// /admin/merchants/:id/billing/payments/health?last=24h).
function MerchantBillingRedirect({
  selectMerchant,
}: {
  selectMerchant(id: string): void
}) {
  const { merchantId, "*": rest } = useParams()
  const location = useLocation()
  const navigate = useNavigate()
  useEffect(() => {
    if (merchantId) selectMerchant(merchantId)
    const suffix = rest ? `/${rest}` : ""
    void navigate(`/billing${suffix}${location.search}`, { replace: true })
  }, [merchantId, rest, location.search, navigate, selectMerchant])
  return <PageLoading />
}

// sections is the sidebar: Billing's pages, the merchant's Team and
// Settings, then the Server's own pages.
function sections(
  team: AdminNavSection,
  server: AdminNavSection,
  billing?: ReturnType<typeof useBillingNav>
): AdminNavSection[] {
  return [
    ...(billing ? [{ label: "Billing", items: billing.items }] : []),
    ...(team.items.length ? [team] : []),
    ...(billing ? [{ label: "Settings", items: [billing.settings] }] : []),
    ...(server.items.length ? [server] : []),
  ]
}

// BillingShell is the shell with billing's pages and bell.
function BillingShell({
  team,
  server,
  ...shell
}: Omit<AdminShellProps, "sections"> & {
  team: AdminNavSection
  server: AdminNavSection
}) {
  const billing = useBillingNav()
  return (
    <AdminShell
      {...shell}
      loading={!billing}
      sections={billing ? sections(team, server, billing) : []}
      actions={<BillingNotifications />}
    />
  )
}
