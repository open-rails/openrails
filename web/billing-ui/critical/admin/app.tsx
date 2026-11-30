/* eslint-disable react-refresh/only-export-components */
import { useMemo, useSyncExternalStore } from "react"
import { createRoot } from "react-dom/client"
import {
  AdminShell,
  BillingAdminPages,
  BillingAdminProvider,
  BillingNotifications,
  useBillingNav,
  type BillingAdminNavigation,
} from "@openrails/billing-ui/admin"

// The console as a host mounts it: its API through this origin's proxy to
// the real router, each request carrying the signed-in staff member's token.
// The spec picks the staff member (localStorage "critical-as").
export interface ConsoleFixture {
  tokens: Record<string, string>
  [key: string]: unknown
}
declare global {
  interface Window {
    consoleFixture: ConsoleFixture
  }
}
const fixture = (await (
  await fetch("/__fixture/config")
).json()) as ConsoleFixture
window.consoleFixture = fixture
const token = fixture.tokens[localStorage.getItem("critical-as") ?? "staff"]
const auth = {
  authFetch(input: string, init?: RequestInit) {
    const headers = new Headers(init?.headers)
    headers.set("Authorization", `Bearer ${token}`)
    return fetch(input, { ...init, headers })
  },
}

// The host's router: the history API.
const subscribe = (notify: () => void) => {
  window.addEventListener("popstate", notify)
  return () => window.removeEventListener("popstate", notify)
}
const here = () => location.pathname + location.search

function Console() {
  const at = useSyncExternalStore(subscribe, here)
  const navigation = useMemo<BillingAdminNavigation>(() => {
    const url = new URL(at, location.origin)
    return {
      pathname: url.pathname,
      search: url.search,
      navigate(to, options) {
        history[options?.replace ? "replaceState" : "pushState"](null, "", to)
        dispatchEvent(new PopStateEvent("popstate"))
      },
    }
  }, [at])
  return (
    <BillingAdminProvider
      baseUrl={`${location.origin}/v1`}
      auth={auth}
      basePath="/console"
      navigation={navigation}
    >
      <Shell navigation={navigation} />
    </BillingAdminProvider>
  )
}

// The shell a host composes: billing's pages, its navigation and its bell.
function Shell({ navigation }: { navigation: BillingAdminNavigation }) {
  const billing = useBillingNav()
  return (
    <AdminShell
      navigation={navigation}
      loading={!billing}
      sections={
        billing
          ? [
              { label: "Billing", items: billing.items },
              { label: "Settings", items: [billing.settings] },
            ]
          : []
      }
      actions={<BillingNotifications />}
    >
      <BillingAdminPages />
    </AdminShell>
  )
}

createRoot(document.getElementById("app")!).render(<Console />)
