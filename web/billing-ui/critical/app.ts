import { createBillingClient, tokenSource } from "@openrails/billing-ui/client"
import {
  BillingNotification,
  BillingProvider,
  PaymentMethodsPanel,
  SubscriptionsPanel,
  type BillingNotificationActions,
  type BillingNotificationItem,
} from "@openrails/billing-ui"
import type { BillingChange } from "@openrails/billing-ui/react"
import { createElement } from "react"
import { createRoot } from "react-dom/client"

type Client = ReturnType<typeof createBillingClient>
export interface Fixture {
  alice: string
  bob: string
  token: string
  otherToken: string
  expiredToken: string
  price: string
  subscriptionPrice: string
  upgradePrice: string
  psp: string
  nmiToken?: string
  nmiPSP?: string
  nmiCardToken?: string
}
declare global {
  interface Window {
    fixture: Fixture
    billing: Client
    calls: string[]
    makeBilling: (token?: string, fault?: string, baseUrl?: string) => Client
    makeRefreshingBilling: () => Client
    showPaymentMethods: (client: Client) => void
    showSubscriptions: (client: Client) => void
    showNotification: (
      item: BillingNotificationItem,
      actions: BillingNotificationActions
    ) => void
    changes: BillingChange[]
    refreshes: number
    fault: string
  }
}
const fixture = (await (await fetch("/__fixture/config")).json()) as Fixture
window.fixture = fixture
window.calls = []
window.refreshes = 0
window.fault = ""
window.changes = []
// One observer per client; a BillingProvider's client, derived by
// withLanguage, is observed too.
const observers = new WeakMap<Client, Client>()
const observe = (client: Client): Client => {
  let observer = observers.get(client)
  if (observer) return observer
  observer = new Proxy(client, {
    get(target, key, receiver) {
      const value = Reflect.get(target, key, receiver) as unknown
      if (typeof value !== "function") return value
      return (...args: unknown[]) => {
        window.calls.push(String(key))
        const result = Reflect.apply(value, target, args) as unknown
        return key === "withLanguage" ? observe(result as Client) : result
      }
    },
  })
  observers.set(client, observer)
  return observer
}
window.makeBilling = (token = fixture.token, fault = "", baseUrl = "/v1") =>
  observe(
    createBillingClient({
      baseUrl,
      getToken: () => token,
      fetch: (input, init) => {
        const headers = new Headers(init.headers)
        if (fault || window.fault)
          headers.set("X-Critical-Fault", fault || window.fault)
        return fetch(input, { ...init, headers })
      },
    })
  )
window.makeRefreshingBilling = () =>
  observe(
    createBillingClient({
      baseUrl: "/v1",
      getToken: tokenSource({
        skew: 0,
        fetchToken: async () => ({
          access_token:
            ++window.refreshes === 1 ? fixture.expiredToken : fixture.token,
          expires_in: 3600,
        }),
      }),
    })
  )
window.billing = window.makeBilling()
window.showPaymentMethods = (client) => {
  const container = document.createElement("div")
  document.body.append(container)
  createRoot(container).render(
    createElement(BillingProvider, {
      client,
      children: createElement(PaymentMethodsPanel),
    })
  )
}
window.showSubscriptions = (client) => {
  const container = document.createElement("div")
  document.body.append(container)
  createRoot(container).render(
    createElement(BillingProvider, {
      client,
      onChange: (change) => window.changes.push(change),
      children: createElement(SubscriptionsPanel),
    })
  )
}
window.showNotification = (item, actions) => {
  const container = document.createElement("div")
  document.body.append(container)
  createRoot(container).render(
    createElement(BillingNotification, { item, actions })
  )
}
document.body.dataset.ready = "true"
