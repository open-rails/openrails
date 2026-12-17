import { useAdminContext, useAdminServices } from "#orba/context"
import { useQuery } from "@tanstack/react-query"

import type { AdminAccess } from "#orck/wire"

// useAccess is what the signed-in staff member may use of each staff route
// group mounted here (GET /v1/access): the console's four areas.
// Undefined while it loads.
export function useAccess(): AdminAccess | undefined {
  const { adminQueries } = useAdminServices()

  return useQuery(adminQueries.access()).data
}

// hasAnyArea reports a caller who may use at least one area; one who may use
// none sees only that they have no access.
export function hasAnyArea(access: AdminAccess): boolean {
  return (
    access.admin === "read" ||
    access.admin === "update" ||
    access.catalog === "read" ||
    access.catalog === "update" ||
    access.merchant_config === "read" ||
    access.merchant_config === "update" ||
    access.pending_actions === "read" ||
    access.pending_actions === "update" ||
    access.metrics === true
  )
}

// useAdminArea reports customer support: customers, subscriptions, payments,
// and invoices.
export function useAdminArea(): boolean {
  const level = useAccess()?.admin
  return level === "read" || level === "update"
}

// useAdminUpdates reports whether the caller may change customers' billing;
// without it customer support is read-only.
export function useAdminUpdates(): boolean {
  return useAccess()?.admin === "update"
}

// useCatalogArea reports the catalog area: its reads and its edits.
export function useCatalogArea(): boolean {
  const level = useAccess()?.catalog
  return level === "read" || level === "update"
}

// useCatalogSells reports what the catalog sells that a customer page's
// sections serve: credit (a product that grants it, archived ones included,
// since customers may still hold their grants) and usage (a meter priced by a
// rate card, on a deployment that serves usage). Undefined while the catalog
// loads. When the caller cannot read the catalog, or the read fails, both are
// assumed: a section is hidden only on evidence, never on a guess.
export function useCatalogSells():
  { credit: boolean; usage: boolean } | undefined {
  const { adminQueries } = useAdminServices()
  const readable = useCatalogArea()
  const access = useAccess()
  const products = useQuery({
    ...adminQueries.allProducts(),
    enabled: readable,
  })
  const meters = useQuery({
    ...adminQueries.allUsageMeters(),
    meta: undefined,
    enabled: readable,
  })
  const served = useUsageServed()
  if (!access) return undefined
  if (!readable || products.isError || meters.isError)
    return { credit: true, usage: served }
  if (!products.data || !meters.data) return undefined
  const usage =
    served &&
    meters.data.data.some(
      (meter) => meter.price_id !== null || meter.plan_price_ids.length > 0
    )
  return {
    credit: products.data.data.some((product) => product.credit_grant) || usage,
    usage,
  }
}

// useMerchantConfigEdits reports whether that configuration can change here:
// Vault holds it. Read from a file it is read-only and its edit routes are not
// mounted, so the console offers no edits.
export function useMerchantConfigEdits(): boolean {
  const { adminQueries } = useAdminServices()

  const { data } = useQuery(adminQueries.config())
  const updates = useMerchantConfigUpdates()
  return (
    updates && (data?.capabilities.features?.merchant_config_edits ?? false)
  )
}

// useSolanaRebillingArmed reports whether the deployment has an armed Solana
// cranker for recurring renewals (GET /v1/config capabilities.features.solana_rebilling).
// Undefined while /v1/config loads or when the server omits the feature flag.
export function useSolanaRebillingArmed(): boolean | undefined {
  const { adminQueries } = useAdminServices()
  const features = useQuery(adminQueries.config()).data?.capabilities.features
  if (!features || !("solana_rebilling" in features)) return undefined
  return Boolean(features.solana_rebilling)
}

// useCatalogWrites reports whether the caller may edit the catalog here: the
// catalog area is theirs and the catalog is the dashboard's, not a file's.
export function useCatalogWrites(): boolean {
  const access = useAccess()
  return access?.catalog === "update" && access.catalog_source === "dashboard"
}

// useCatalogAdminUpdates reports whether the caller has catalog update access
// for database-backed catalog resources such as discounts and promo codes.
export function useCatalogAdminUpdates(): boolean {
  return useAccess()?.catalog === "update"
}

// useCatalogFromFile reports a catalog that comes from a file: read-only here.
export function useCatalogFromFile(): boolean {
  return useAccess()?.catalog_source === "file"
}

// useMerchantConfig reports the merchant's own configuration: PSPs, settings
// and incidents.
export function useMerchantConfig(): boolean {
  const level = useAccess()?.merchant_config
  return level === "read" || level === "update"
}

// useMerchantConfigUpdates reports authority to change merchant configuration,
// including operational actions that do not edit its source document.
export function useMerchantConfigUpdates(): boolean {
  return useAccess()?.merchant_config === "update"
}

// usePendingActions reports the merchant's concrete staged/held action queue.
export function usePendingActions(): boolean {
  const level = useAccess()?.pending_actions
  return level === "read" || level === "update"
}

// usePendingActionsUpdates reports authority to release what a hold holds
// or cancel a waiting operation (an incident's release_held, discard_held and
// cancel_operation).
export function usePendingActionsUpdates(): boolean {
  return useAccess()?.pending_actions === "update"
}

// useDeploymentIncidents reports a root operator, who reads the deployment's
// own incidents beside the merchant's.
export function useDeploymentIncidents(): boolean {
  const level = useAccess()?.deployment_incidents
  return level === "read" || level === "update"
}

// isDeploymentOnly reports a root operator over the deployment's own
// incidents and nothing else: no merchant open, a connection bound to none,
// and no merchant area (a host's Deployment area).
export function isDeploymentOnly(
  access: AdminAccess,
  merchantId: string
): boolean {
  return (
    !merchantId &&
    !access.scope_id &&
    !hasAnyArea(access) &&
    (access.deployment_incidents === "read" ||
      access.deployment_incidents === "update")
  )
}

// useIncidentPages reports a caller who opens the incident pages: one who
// reads the merchant's configuration, or a root operator in a host's
// Deployment area.
export function useIncidentPages(): boolean {
  const { activeMerchant } = useAdminContext()
  const access = useAccess()
  const merchantConfig = useMerchantConfig()
  return (
    merchantConfig ||
    (access !== undefined && isDeploymentOnly(access, activeMerchant.id))
  )
}

// useDeploymentIncidentUpdates reports a root operator who also acknowledges,
// snoozes, dismisses and resolves the deployment's incidents.
export function useDeploymentIncidentUpdates(): boolean {
  return useAccess()?.deployment_incidents === "update"
}

// useMetrics reports business metrics: the dashboard, its widgets, the Ops
// gauges.
export function useMetrics(): boolean {
  return useAccess()?.metrics === true
}

// useUsageServed reports whether the deployment serves usage (GET /config
// usage: an event store is attached); its usage pages hide otherwise. True
// while the configuration loads.
export function useUsageServed(): boolean {
  const { adminQueries } = useAdminServices()
  return useQuery(adminQueries.config()).data?.usage ?? true
}

// useMeteringArea reports the catalog's metering pages: the catalog area on
// a deployment that serves usage.
export function useMeteringArea(): boolean {
  const catalog = useCatalogArea()
  return useUsageServed() && catalog
}

// useDashboardLayout reports whether the caller may edit the dashboard's
// layout: it shows metrics and is the merchant's configuration.
export function useDashboardLayout(): boolean {
  const access = useAccess()
  return access?.metrics === true && access.merchant_config === "update"
}

// configTabs are the settings tabs that are the merchant's configuration.
const configTabs = ["merchant"]

// settingsTab is the settings tab shown for the requested one: the first tab
// when none is requested, the requested one is not shown, or the tabs are not
// the caller's: the configuration tabs need MerchantConfig. others are the
// host's additional settings tabs.
export function settingsTab(
  requested: string | null,
  config: boolean,
  others: string[] = []
) {
  const shown = [...(config ? configTabs : []), ...others]
  const first = shown[0] ?? "merchant"
  if (!requested || !shown.includes(requested)) return first
  return requested
}
