import {
  lazy,
  Suspense,
  useCallback,
  useMemo,
  useState,
  type ReactNode,
} from "react"
import { Link, Route, Routes, useLocation, useNavigate } from "react-router-dom"
import { AuthUiProvider } from "@openrails/auth-ui/provider"
import { useGroupAdminAccess } from "@openrails/auth-ui/admin"
import {
  BillingAdmin,
  useBillingAdminAccess,
  type AdminAccess,
  type BillingAdminMerchant,
} from "@openrails/billing-ui/admin"
import type { AuthClient } from "@openrails/auth-ui/client"
import { useIdentity } from "./lib/identity"
import { useMerchantDirectory } from "./lib/directory"
import { NewMerchantPage } from "./pages/new-merchant"
import { useOwnAccounts } from "./lib/own-accounts"
import { takeMerchantFromHash } from "./lib/merchant"
import { Redirect, useRedirect } from "./lib/redirect"
import {
  BILLING_APPEARANCE,
  ConsoleLoading,
  ConsoleShell,
  PageLoading,
} from "./frame"
import type { BootstrapConfig } from "./config"

const requestedMerchant = takeMerchantFromHash()

// AuthKit's pages load when opened: the billing pages need none of them.
const AccessPage = lazy(() =>
  import("./pages/access").then((m) => ({ default: m.AccessPage }))
)
const TeamPage = lazy(() =>
  import("./pages/team").then((m) => ({ default: m.TeamPage }))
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
  const [rootGroup, setRootGroup] = useState<boolean>()
  const group = (rootGroup ?? root) && root ? "root" : (merchant?.id ?? "root")
  const setGroup = (value: string) => setRootGroup(value === "root")
  const access = useGroupAdminAccess({
    auth,
    baseUrl: config.auth_base_url,
    group,
  })
  const location = useLocation(),
    navigate = useNavigate(),
    redirect = useRedirect()
  const [theme, setTheme] = useState<"light" | "dark">("light")
  // Stable while the location holds: BillingAdmin re-renders its pages only
  // when what it is given changes, not on every render of this shell (an
  // identity refresh).
  const navigation = useMemo(
    () => ({
      pathname: "/admin" + location.pathname,
      search: location.search,
      navigate(to: string, options?: { replace?: boolean }) {
        const path = to.slice("/admin".length) || "/"
        if (options?.replace) redirect(path)
        else void navigate(path)
      },
    }),
    [location.pathname, location.search, navigate, redirect]
  )
  const onMerchantChange = useCallback(
    (item: BillingAdminMerchant) => selectMerchant(item.id),
    [selectMerchant]
  )
  const hasAccess = !!access?.any
  // Operators manage operators where the server runs its own accounts.
  const ownAccounts = useOwnAccounts()
  const team = root && ownAccounts.team
  const initial = billing ? "/billing" : hasAccess ? "/access" : "/account"
  return (
    <AuthUiProvider appearance={{ theme }}>
      <ConsoleShell
        theme={theme}
        header={
          <>
            {merchants.length > 0 && (
              <label>
                Merchant{" "}
                <select
                  value={merchant?.id ?? ""}
                  onChange={(event) => selectMerchant(event.target.value)}
                >
                  {merchants.map((item) => (
                    <option key={item.id} value={item.id}>
                      {item.display_name || item.slug}
                    </option>
                  ))}
                </select>
              </label>
            )}
            {root && <Link to="/merchants/new">New merchant</Link>}
            <button
              onClick={() =>
                setTheme((value) => (value === "light" ? "dark" : "light"))
              }
            >
              {theme === "light" ? "Dark" : "Light"} theme
            </button>
            <button onClick={() => void identity.signOut()}>Sign out</button>
          </>
        }
        tabs={
          <>
            {billing && <Link to="/billing">Billing</Link>}
            {hasAccess && <Link to="/access">Access</Link>}
            {team && <Link to="/team">Team</Link>}
            <Link to="/account">Account</Link>
          </>
        }
      >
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
                  <BillingAdmin
                    baseUrl={config.api_base_url}
                    auth={auth}
                    merchant={merchant}
                    merchants={merchants}
                    onMerchantChange={onMerchantChange}
                    basePath="/admin/billing"
                    navigation={navigation}
                    exchange={config.exchange ?? undefined}
                    access={billingAccess}
                    newMerchantHref={root ? "/admin/merchants/new" : undefined}
                    appearance={BILLING_APPEARANCE}
                  />
                ) : (
                  <p className="console-empty">
                    No billing access. Choose a merchant where you hold a
                    billing role.
                  </p>
                )
              }
            />
            <Route
              path="access/*"
              element={
                <>
                  {root && (
                    <label className="console-scope">
                      Manage access for{" "}
                      <select
                        value={group}
                        onChange={(event) => setGroup(event.target.value)}
                      >
                        {merchant && (
                          <option value={merchant.id}>
                            {merchant.display_name || merchant.slug}
                          </option>
                        )}
                        <option value="root">All-merchants staff</option>
                      </select>
                    </label>
                  )}
                  {access && (
                    <AccessPage
                      auth={auth}
                      baseUrl={config.auth_base_url}
                      group={group}
                      access={access}
                      navigation={navigation}
                    />
                  )}
                </>
              }
            />
            <Route
              path="team/*"
              element={
                team ? (
                  <TeamPage
                    auth={auth}
                    baseUrl={config.auth_base_url}
                    navigation={navigation}
                  />
                ) : (
                  <p className="console-empty">No access to the team.</p>
                )
              }
            />
            <Route
              path="merchants/new"
              element={
                loading ? (
                  <p role="status" className="console-empty">
                    Loading the merchant directory…
                  </p>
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
                  <p role="status" className="console-empty">
                    Loading the merchant directory…
                  </p>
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
      </ConsoleShell>
    </AuthUiProvider>
  )
}
