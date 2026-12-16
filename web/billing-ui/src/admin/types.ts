import type { CSSProperties, ReactNode } from "react"
import type { QueryClient } from "@tanstack/react-query"
import type { BillingAppearance } from "#orck/react"
import type { AdminAccess, Customer } from "#orck/wire"

/** The host's authenticated transport. Tokens remain with the host. */
export interface BillingAdminAuth {
  authFetch(input: string, init?: RequestInit): Promise<Response>
  resourceFetch?(
    input: string,
    init: RequestInit & BillingAdminResource
  ): Promise<Response>
}

export interface BillingAdminResource {
  resource: string
  scope?: string
  group: string
}

/** Wraps sensitive admin requests to re-authenticate on 401 step_up_required and retry (e.g. AuthKit's `useStepUpGuard()`). */
export type BillingAdminGuard = <T>(action: () => Promise<T>) => Promise<T>

/** The host router's current location and navigation operation. */
export interface BillingAdminNavigation {
  pathname: string
  search: string
  navigate(to: string, options?: { replace?: boolean }): void
}

export type MerchantEnvironment = "live" | "test"

export interface BillingAdminMerchant {
  id: string
  slug: string
  display_name?: string
  role?: string
  environment?: MerchantEnvironment
  paired_merchant_id?: string | null
}

export interface BillingAdminSettingsTab {
  value: string
  title: string
  element: ReactNode
}

export interface BillingAdminProps {
  /** The engine's API prefix, including /v1. */
  baseUrl: string
  auth: BillingAdminAuth
  /** Optional step-up guard (such as AuthKit's `useStepUpGuard()`) invoked around admin requests to handle 401 `step_up_required` and retry. */
  guard?: BillingAdminGuard
  basePath?: string
  navigation?: BillingAdminNavigation
  /**
   * Built-in navigation chrome rendered by `<BillingAdmin>` above the active
   * billing page.
   *
   * - `"bar"` (default on `<BillingAdmin>`): renders a compact built-in
   *   billing navigation bar (permission-filtered links and active section
   *   sub-navigation from `useBillingNav()`, plus `<BillingNotifications />`)
   *   above `<BillingAdminPages />` so drop-in hosts work out of the box
   *   without mis-wiring a custom shell.
   * - `"none"`: renders `<BillingAdminPages />` content-only. When composing
   *   billing into a host shell (`<AdminShell>` or a custom sidebar), prefer
   *   lifting `<BillingAdminProvider>` above your shell and mounting
   *   `<BillingAdminPages />` directly.
   */
  navigationChrome?: "bar" | "none"
  merchant?: string | BillingAdminMerchant
  /** The standalone server's resource; each selected merchant supplies group. */
  exchange?: Omit<BillingAdminResource, "group">
  /**
   * What the caller may use at `merchant`, as the host already read it
   * (`useBillingAdminAccess`): the console opens without reading it again.
   */
  access?: AdminAccess
  settingsTabs?: BillingAdminSettingsTab[]
  customerPanels?: (customer: Customer) => ReactNode
  userHref?: (id: string) => string
  appearance?: BillingAppearance
  className?: string
  style?: CSSProperties
  queryClient?: QueryClient
  language?: string
}
