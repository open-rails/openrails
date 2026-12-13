import { createContext, useContext } from "react"

import type { BillingClient } from "../client/client"
import type { CustomerConfig, SubscriptionChange } from "../client/types"
import type { ConfigStore } from "./config"

export interface CancellationReasonOption {
  value: string
  label: string
  allowComment?: boolean
}

export interface CancellationFeedback {
  reason: string
  comment?: string
}

export type BillingChange =
  | {
      type: "subscription.canceled"
      subscriptionId: string
      feedback?: CancellationFeedback
    }
  | {
      type: "subscription.resumed"
      subscriptionId: string
    }
  | {
      type: "subscription.payment_method_changed"
      subscriptionId: string
      /** null: the subscription follows the default card. */
      paymentMethodId: string | null
    }
  | {
      type: "subscription.changed"
      subscriptionId: string
      /** `status` may still be `processing` or `requires_action`. */
      change: SubscriptionChange
    }
  | {
      type:
        | "payment_method.added"
        | "payment_method.removed"
        | "payment_method.default_changed"
      paymentMethodId: string
    }
  | {
      type: "mandate.revoked"
      mandateId: string
    }
  | {
      type: "credit_balance.low_balance_line_updated"
      currency: string
    }
  | {
      type: "invoice.paid"
      invoiceId: string
    }
  | {
      type: "discount.claimed"
      discountId: string
    }

export const BILLING_RESOURCES = [
  "subscriptions",
  "paymentMethods",
  "payments",
  "invoices",
  "usage",
  "entitlements",
  "allowances",
  "wallet",
  "mandates",
  "discounts",
] as const

export type BillingResource = (typeof BILLING_RESOURCES)[number]
export type BillingVersions = Readonly<Record<BillingResource, number>>
export type BillingRefresh = (resources?: readonly BillingResource[]) => void

export function initialBillingVersions(): BillingVersions {
  return {
    subscriptions: 0,
    paymentMethods: 0,
    payments: 0,
    invoices: 0,
    usage: 0,
    entitlements: 0,
    allowances: 0,
    wallet: 0,
    mandates: 0,
    discounts: 0,
  }
}

export function bumpBillingVersions(
  current: BillingVersions,
  resources: readonly BillingResource[] = BILLING_RESOURCES
): BillingVersions {
  if (resources.length === 0) return current
  const next: Record<BillingResource, number> = { ...current }
  for (const resource of new Set(resources)) next[resource] += 1
  return next
}

export function resourcesForChange(
  change: BillingChange
): readonly BillingResource[] {
  switch (change.type) {
    case "subscription.canceled":
    case "subscription.resumed":
    case "subscription.payment_method_changed":
      return ["subscriptions", "paymentMethods", "mandates"]
    case "subscription.changed":
      return [
        "subscriptions",
        "paymentMethods",
        "payments",
        "invoices",
        "entitlements",
        "allowances",
        "mandates",
        "discounts",
        "wallet",
      ]
    case "payment_method.added":
    case "payment_method.removed":
      return ["paymentMethods", "mandates"]
    case "payment_method.default_changed":
      return ["paymentMethods", "subscriptions", "mandates"]
    case "mandate.revoked":
      return ["mandates", "subscriptions", "invoices", "paymentMethods"]
    case "credit_balance.low_balance_line_updated":
      return ["wallet"]
    case "invoice.paid":
      return [
        "invoices",
        "payments",
        "wallet",
        "subscriptions",
        "entitlements",
        "allowances",
        "discounts",
      ]
    case "discount.claimed":
      return ["discounts"]
  }
}

export interface BillingContextValue {
  client: BillingClient
  /**
   * Monotonic counter bumped on every mutation or `refresh()` call.
   * Prefer `versions[resource]` to avoid refetching unrelated resources.
   */
  version: number
  /** Per-resource invalidation counters; hooks subscribe only to the resources they read. */
  versions: BillingVersions
  notify(change: BillingChange): void
  /**
   * Refetch hooks after a host-side change. With no arguments, invalidates
   * every resource; with a resource list, invalidates only those resources.
   */
  refresh: BillingRefresh
  /** The shared `GET /config`; read it with `useConfig()`. */
  config: ConfigStore
  /** The shared `GET /me/config`; read it with `useCustomerConfig()`. */
  customerConfig: ConfigStore<CustomerConfig>
}

export const BillingContext = createContext<BillingContextValue | null>(null)

export function useBillingContext(): BillingContextValue {
  const ctx = useContext(BillingContext)
  if (!ctx) throw new Error("billing-ui: wrap the tree in <BillingProvider>")
  return ctx
}

export const useBillingClient = (): BillingClient => useBillingContext().client

export const useBillingRefresh = (): BillingRefresh =>
  useBillingContext().refresh

/** The billing context when a BillingProvider is present, else null. */
export const useOptionalBillingContext = (): BillingContextValue | null =>
  useContext(BillingContext)
