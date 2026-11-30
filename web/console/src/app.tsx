import { lazy, Suspense, useMemo } from "react"
import type { AuthClient } from "@openrails/auth-ui/client"
import { Route, Routes, useLocation, useNavigate } from "react-router-dom"
import { ConsoleSession, createConsoleSession } from "./lib/session"
import { useIdentity } from "./lib/identity"
import { Redirect } from "./lib/redirect"
import { MerchantWorkspace } from "./workspace"
import { ConsoleLoading } from "./frame"
import type { BootstrapConfig } from "./config"

// Sign-in, setup and account links are AuthKit's pages, loaded when opened.
const LoginPage = lazy(() =>
  import("./pages/login").then((m) => ({ default: m.LoginPage }))
)
const AccountLinkPage = lazy(() =>
  import("./pages/account-links").then((m) => ({ default: m.AccountLinkPage }))
)
const SetupPage = lazy(() =>
  import("./pages/staff").then((m) => ({ default: m.SetupPage }))
)
const InvitePage = lazy(() =>
  import("./pages/staff").then((m) => ({ default: m.InvitePage }))
)

// Before the configuration arrives a signed-in page shows its frame.
export function ConsoleBoot() {
  return (
    <Routes>
      {[
        "/login",
        "/setup",
        "/invite",
        "/reset",
        "/verify",
        "/passwordless",
      ].map((path) => (
        <Route key={path} path={path} element={null} />
      ))}
      <Route path="*" element={<ConsoleLoading />} />
    </Routes>
  )
}

export function ConsoleApp({ config }: { config: BootstrapConfig }) {
  const auth = useMemo(() => createConsoleSession(config), [config])
  const navigate = useNavigate()
  return (
    <ConsoleSession auth={auth}>
      <Suspense
        fallback={
          <p role="status" className="console-empty">
            Loading…
          </p>
        }
      >
        <Routes>
          <Route path="/login" element={<LoginPage />} />
          <Route path="/setup" element={<SetupPage />} />
          <Route path="/invite" element={<InvitePage />} />
          {(["reset", "verify", "passwordless"] as const).map((kind) => (
            <Route
              key={kind}
              path={`/${kind}`}
              element={
                <AccountLinkPage
                  auth={auth}
                  kind={kind}
                  navigate={(to) => void navigate(to)}
                  onDone={(to) => void navigate(to ?? "/")}
                />
              }
            />
          ))}
          <Route path="*" element={<SignedIn config={config} auth={auth} />} />
        </Routes>
      </Suspense>
    </ConsoleSession>
  )
}

function SignedIn({
  config,
  auth,
}: {
  config: BootstrapConfig
  auth: AuthClient
}) {
  const identity = useIdentity()
  const location = useLocation()
  if (identity.status === "signed_out")
    return (
      <Redirect
        to={`/login?return_to=${encodeURIComponent(location.pathname + location.search)}`}
      />
    )
  // The session restores beneath the frame, which fills in once it is back.
  if (!identity.user) return <ConsoleLoading />
  return (
    <MerchantWorkspace
      key={identity.user.id}
      config={config}
      auth={auth}
      subject={identity.user.id}
    />
  )
}
