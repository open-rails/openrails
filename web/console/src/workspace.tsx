import {
  lazy,
  Suspense,
  useCallback,
  useEffect,
  useMemo,
  useState,
  type ReactNode,
} from "react"
import {
  Link,
  Route,
  Routes,
  useLocation,
  useNavigate,
  useParams,
} from "react-router-dom"
import { AuthUiProvider } from "@openrails/auth-ui/provider"
import { useGroupAdminAccess } from "@openrails/auth-ui/admin"
import {
  AdminShell,
  BillingAdminPages,
  BillingAdminProvider,
  BillingNotifications,
  selectDefaultMerchant,
  useBillingAdminAccess,
  useBillingNav,
  type AdminAccess,
  type AdminNavSection,
  type AdminShellDeploymentScope,
  type AdminShellProps,
  type BillingAdminMerchant,
} from "@openrails/billing-ui/admin"
import type { AuthClient } from "@openrails/auth-ui/client"
import { useIdentity } from "./lib/identity"
import { useMerchantDirectory } from "./lib/directory"
import { SetupMerchantPage } from "./pages/setup-merchant"
import { DeploymentMerchantsPage } from "./pages/deployment-merchants"
import { DeploymentIncidentsPage } from "./pages/deployment-incidents"
import { useOwnAccounts } from "./lib/own-accounts"
import { takeMerchantFromHash } from "./lib/merchant"
import { Redirect } from "./lib/redirect"
import {
  buildDeploymentSections,
  buildMerchantSections,
  canAccessDeploymentConfig,
  canUseDeploymentScope,
  defaultDeploymentPath,
  deploymentOperatorsGate,
  isDeploymentLandingPending,
  merchantSwitchRedirect,
  resolveActiveScope,
  type ConsoleScope,
} from "./lib/scope"
import { KeyIcon, ShieldKeyIcon, UserGroupIcon } from "./lib/icons"
import {
  ConsoleFrame,
  ConsoleLoading,
  PageLoading,
  useShellNavigation,
} from "./frame"
import type { BootstrapConfig, DeploymentConfigAccess } from "./config"

const requestedMerchant = takeMerchantFromHash()

// AuthKit's pages and deployment views load when opened.
const AccessPage = lazy(() =>
  import("./pages/access").then((m) => ({ default: m.AccessPage }))
)
const ServerOperatorsPage = lazy(() =>
  import("./pages/server-operators").then((m) => ({
    default: m.ServerOperatorsPage,
  }))
)
const DeploymentSettingsPage = lazy(() =>
  import("./pages/deployment-settings").then((m) => ({
    default: m.DeploymentSettingsPage,
  }))
)
const AccountPage = lazy(() =>
  import("./pages/account").then((m) => ({ default: m.AccountPage }))
)

function readSavedScope(subject: string): ConsoleScope {
  if (requestedMerchant) return "merchant"
  const saved = sessionStorage.getItem(`openrails.console.scope.${subject}`)
  return saved === "deployment" ? "deployment" : "merchant"
}

export function MerchantWorkspace({
  config,
  auth,
  subject,
}: {
  config: BootstrapConfig
  auth: AuthClient
  subject: string
}) {
  const location = useLocation()
  const directory = useMerchantDirectory(auth, subject)
  const [selected, setSelected] = useState(
    () =>
      requestedMerchant ??
      sessionStorage.getItem(`openrails.console.merchant.${subject}`) ??
      ""
  )
  const [preferredScope, setPreferredScope] = useState<ConsoleScope>(() =>
    readSavedScope(subject)
  )
  const selectScope = useCallback(
    (next: ConsoleScope) => {
      sessionStorage.setItem(`openrails.console.scope.${subject}`, next)
      setPreferredScope(next)
    },
    [subject]
  )
  const selectMerchant = useCallback(
    (id: string) => {
      sessionStorage.setItem(`openrails.console.merchant.${subject}`, id)
      sessionStorage.setItem(`openrails.console.scope.${subject}`, "merchant")
      setSelected(id)
      setPreferredScope("merchant")
    },
    [subject]
  )

  const merchants = directory.data?.merchants
  const merchant = selectDefaultMerchant(merchants, selected)
  const root = directory.data?.root ?? false
  const deploymentConfig = directory.data?.deploymentConfig ?? "none"
  const deploymentIncidents = directory.data?.deploymentIncidents ?? "none"
  const deploymentBreakerReset = directory.data?.deploymentBreakerReset ?? false
  const hasDeploymentScope = canUseDeploymentScope(root, deploymentConfig)
  const activeScope = directory.data
    ? resolveActiveScope({
        pathname: location.pathname,
        preferred: preferredScope,
        hasDeploymentScope,
        merchantCount: directory.data.merchants.length,
      })
    : "merchant"
  const deploymentMode = activeScope === "deployment"

  // Read once per merchant when in merchant scope; skipped in Deployment scope
  // and on 0-merchant deployments.
  const billingAccess = useBillingAdminAccess({
    baseUrl: config.api_base_url,
    auth,
    merchant: deploymentMode ? undefined : merchant,
    exchange: config.exchange ?? undefined,
    enabled:
      !!directory.data && !directory.data.error && !deploymentMode && !!merchant,
  })

  // Until the directory first answers the frame shows: it decides the scope
  // whose access the tabs read.
  if (!directory.data) return <ConsoleLoading />
  const data = billingAccess.data
  const billing =
    !deploymentMode &&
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
      <button type="button" onClick={directory.retry}>
        Try again
      </button>
    </div>
  ) : !deploymentMode && billingAccess.error ? (
    <div role="alert" className="console-empty">
      {billingAccess.error.message}{" "}
      <button type="button" onClick={billingAccess.refetch}>
        Try again
      </button>
    </div>
  ) : null
  return (
    <Workspace
      config={config}
      auth={auth}
      merchant={merchant}
      merchants={directory.data.merchants}
      root={root}
      deploymentConfig={deploymentConfig}
      deploymentIncidents={deploymentIncidents}
      deploymentBreakerReset={deploymentBreakerReset}
      deploymentMode={deploymentMode}
      hasDeploymentScope={hasDeploymentScope}
      selectScope={selectScope}
      selectMerchant={selectMerchant}
      merchantCreated={(created) => {
        selectMerchant(created.id)
        directory.retry()
      }}
      billing={billing}
      billingAccess={data}
      loading={
        directory.pending || (!deploymentMode && billingAccess.isPending)
      }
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
  deploymentConfig: DeploymentConfigAccess
  deploymentIncidents: DeploymentConfigAccess
  deploymentBreakerReset: boolean
  deploymentMode: boolean
  hasDeploymentScope: boolean
  selectScope(scope: ConsoleScope): void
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
  deploymentConfig,
  deploymentIncidents,
  deploymentBreakerReset,
  deploymentMode,
  hasDeploymentScope,
  selectScope,
  selectMerchant,
  merchantCreated,
  billing,
  billingAccess,
  loading,
  alert,
}: WorkspaceProps) {
  const identity = useIdentity()
  const location = useLocation()
  const navigate = useNavigate()
  const group = !deploymentMode && merchant ? merchant.id : "root"
  const access = useGroupAdminAccess({
    auth,
    baseUrl: config.auth_base_url,
    group,
  })
  const navigation = useShellNavigation()
  const [theme, setTheme] = useState<"light" | "dark">("light")
  // Operators manage operators where the server runs its own accounts.
  const ownAccounts = useOwnAccounts()
  const operators = root && ownAccounts.team
  const operatorsGate = deploymentOperatorsGate({
    root,
    ownAccountsLoading: ownAccounts.loading,
    ownAccountsTeam: ownAccounts.team,
  })
  const deploymentLandingPending = isDeploymentLandingPending({
    root,
    ownAccountsLoading: ownAccounts.loading,
    deploymentConfig,
  })
  const canReadDeploymentConfig = canAccessDeploymentConfig(deploymentConfig)
  const deploymentLanding = defaultDeploymentPath({
    root,
    operators,
    deploymentConfig,
  })

  const onMerchantChange = useCallback(
    (item: BillingAdminMerchant) => {
      selectMerchant(item.id)
      const redirect = merchantSwitchRedirect(location.pathname)
      if (redirect) {
        void navigate(redirect)
      }
    },
    [location.pathname, navigate, selectMerchant]
  )
  const onSelectDeployment = useCallback(() => {
    selectScope("deployment")
    void navigate(deploymentLanding)
  }, [deploymentLanding, navigate, selectScope])

  const hasAccess = !deploymentMode && !!merchant && !!access?.any
  const initial = deploymentMode
    ? deploymentLanding
    : billing
      ? "/billing"
      : hasAccess
        ? "/access"
        : hasDeploymentScope
          ? deploymentLanding
          : "/account"
  const user = identity.user
  const deploymentScope: AdminShellDeploymentScope | undefined =
    hasDeploymentScope
      ? {
          active: deploymentMode,
          onSelect: onSelectDeployment,
        }
      : undefined

  const billingAppearance = useMemo(() => ({ theme }), [theme])
  const shell = {
    navigation,
    deployment: deploymentScope,
    merchants,
    merchant,
    onMerchantChange,
    newMerchantHref:
      root && merchants.length === 0 ? "/admin/setup/merchant" : undefined,
    account: {
      name: user?.username || user?.email || "Account",
      detail: user?.username ? user.email : undefined,
      settingsHref: "/admin/account",
      onSignOut: () => void identity.signOut(),
    },
    onThemeChange: setTheme,
    appearance: billingAppearance,
  }

  // Strictly merchant-scoped Team navigation (zero Deployment / Server clutter).
  const teamSection: AdminNavSection = {
    label: "Team",
    items: hasAccess
      ? [
          access.members.read || access.invite
            ? {
                title: "People",
                href: "/admin/access/members",
                icon: UserGroupIcon,
              }
            : null,
          access.credentials.read
            ? {
                title: "API keys",
                href: "/admin/access/keys",
                icon: KeyIcon,
              }
            : null,
          access.credentials.read
            ? {
                title: "Signing keys",
                href: "/admin/access/applications",
                icon: ShieldKeyIcon,
              }
            : null,
        ].filter((item) => item !== null)
      : [],
  }

  // Strictly deployment-wide navigation when Deployment is selected top-left.
  const deploymentSections = useMemo(
    () =>
      buildDeploymentSections({
        root,
        operators,
        deploymentConfig,
        deploymentIncidents,
      }),
    [root, operators, deploymentConfig, deploymentIncidents]
  )

  const authUiAppearance = useMemo(() => ({ theme }), [theme])
  const pages = (
    <AuthUiProvider appearance={authUiAppearance}>
      {alert}
      <Suspense fallback={<PageLoading />}>
        <Routes>
          <Route
            index
            element={
              loading ||
              (!deploymentMode && access?.status === "loading") ||
              (deploymentMode && deploymentLandingPending) ? (
                <PageLoading />
              ) : (
                <Redirect to={initial} />
              )
            }
          />
          <Route
            path="deployment"
            element={
              deploymentLandingPending ? (
                <PageLoading />
              ) : hasDeploymentScope ? (
                <Redirect to={deploymentLanding} />
              ) : (
                <Redirect to="/" />
              )
            }
          />
          <Route
            path="deployment/settings"
            element={
              canReadDeploymentConfig ? (
                <DeploymentSettingsPage
                  auth={auth}
                  apiBaseUrl={config.api_base_url}
                  access={deploymentConfig}
                />
              ) : (
                <p className="console-empty">
                  Only deployment operators with deployment configuration access
                  can view deployment settings.
                </p>
              )
            }
          />
          <Route
            path="deployment/operators/*"
            element={
              operatorsGate === "loading" ? (
                <PageLoading />
              ) : operatorsGate === "allow" ? (
                <ServerOperatorsPage
                  auth={auth}
                  baseUrl={config.auth_base_url}
                  navigation={navigation}
                />
              ) : (
                <p className="console-empty">
                  Only this deployment's operators see its operators.
                </p>
              )
            }
          />
          {/* A deployment incident notice links /deployment/incidents/{id}. */}
          <Route
            path="deployment/incidents/*"
            element={<DeploymentIncidentLink />}
          />
          <Route
            path="deployment/ops/*"
            element={
              canAccessDeploymentConfig(deploymentIncidents) ? (
                <DeploymentIncidentsPage
                  apiBaseUrl={config.api_base_url}
                  auth={auth}
                  access={deploymentIncidents}
                  breakerReset={deploymentBreakerReset}
                  navigation={navigation}
                  theme={theme}
                />
              ) : (
                <p className="console-empty">
                  Only deployment operators with configuration access can view
                  the deployment's incidents.
                </p>
              )
            }
          />
          <Route
            path="deployment/merchants"
            element={
              <DeploymentMerchantsPage
                merchants={merchants}
                root={root}
                onOpenMerchant={selectMerchant}
              />
            }
          />
          {/* Backwards-compatible redirects from legacy Server/Operators paths. */}
          <Route path="operators/*" element={<DeploymentOperatorsRedirect />} />
          <Route
            path="server/operators/*"
            element={<DeploymentOperatorsRedirect />}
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
            path="merchants/:merchantId/billing/*"
            element={
              <MerchantBillingRedirect selectMerchant={selectMerchant} />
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
                <SetupMerchantPage
                  auth={auth}
                  apiBaseURL={config.api_base_url}
                  root={root}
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
      {!deploymentMode && billing && merchant && !loading ? (
        <BillingAdminProvider
          baseUrl={config.api_base_url}
          auth={auth}
          merchant={merchant}
          basePath="/admin/billing"
          navigation={navigation}
          exchange={config.exchange ?? undefined}
          access={billingAccess}
          appearance={billingAppearance}
        >
          <BillingShell {...shell} team={teamSection}>
            {pages}
          </BillingShell>
        </BillingAdminProvider>
      ) : (
        <AdminShell
          {...shell}
          loading={loading}
          sections={
            loading
              ? []
              : deploymentMode
                ? deploymentSections
                : buildMerchantSections(teamSection)
          }
        >
          {pages}
        </AdminShell>
      )}
    </ConsoleFrame>
  )
}

function DeploymentOperatorsRedirect() {
  const { "*": rest } = useParams()
  const location = useLocation()
  const suffix = rest ? `/${rest}` : ""
  return <Redirect to={`/deployment/operators${suffix}${location.search}`} />
}

// DeploymentIncidentLink opens a deployment incident notice's link
// (/deployment/incidents[/{id}]) on the billing console's incident pages.
function DeploymentIncidentLink() {
  const { "*": rest } = useParams()
  const location = useLocation()
  const suffix = rest ? `/${rest}` : ""
  return (
    <Redirect to={`/deployment/ops/incidents${suffix}${location.search}`} />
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

// BillingShell is the merchant shell with billing's pages, team, and bell.
function BillingShell({
  team,
  ...shell
}: Omit<AdminShellProps, "sections"> & {
  team: AdminNavSection
}) {
  const billing = useBillingNav()
  return (
    <AdminShell
      {...shell}
      loading={!billing}
      sections={billing ? buildMerchantSections(team, billing) : []}
      actions={<BillingNotifications />}
    />
  )
}
