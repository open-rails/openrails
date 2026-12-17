import type {
  AdminNavItem,
  AdminNavSection,
  useBillingNav,
} from "@openrails/billing-ui/admin"
import type { DeploymentConfigAccess } from "../config"
import {
  AlertIcon,
  CreditCardIcon,
  SettingsIcon,
  StoreIcon,
  TaxesIcon,
  UserShieldIcon,
} from "./icons"

export type ConsoleScope = "deployment" | "merchant"

export function canAccessDeploymentConfig(
  access: DeploymentConfigAccess
): boolean {
  return access === "read" || access === "update"
}

export function canUseDeploymentScope(
  root: boolean,
  deploymentConfig: DeploymentConfigAccess
): boolean {
  return root || canAccessDeploymentConfig(deploymentConfig)
}

export function isDeploymentPath(pathname: string): boolean {
  return (
    pathname === "/deployment" ||
    pathname.startsWith("/deployment/") ||
    pathname === "/operators" ||
    pathname.startsWith("/operators/") ||
    pathname === "/server" ||
    pathname.startsWith("/server/")
  )
}

export function isMerchantPath(pathname: string): boolean {
  return (
    pathname === "/billing" ||
    pathname.startsWith("/billing/") ||
    pathname === "/access" ||
    pathname.startsWith("/access/")
  )
}

// Preserves the current merchant route when switching merchants (including
// Live <-> Test), redirecting only when leaving a deployment-scoped route.
export function merchantSwitchRedirect(pathname: string): string | null {
  return isDeploymentPath(pathname) ? "/" : null
}

export function resolveActiveScope(options: {
  pathname: string
  preferred: ConsoleScope
  hasDeploymentScope: boolean
  merchantCount: number
}): ConsoleScope {
  if (!options.hasDeploymentScope) return "merchant"
  if (isDeploymentPath(options.pathname)) return "deployment"
  if (isMerchantPath(options.pathname)) return "merchant"
  if (options.merchantCount === 0) return "deployment"
  return options.preferred
}

export function defaultDeploymentPath(options: {
  root: boolean
  operators: boolean
  deploymentConfig: DeploymentConfigAccess
}): string {
  if (canAccessDeploymentConfig(options.deploymentConfig))
    return "/deployment/settings"
  if (options.operators) return "/deployment/operators"
  if (options.root) return "/deployment/merchants"
  return "/account"
}

export type DeploymentOperatorsGate = "loading" | "allow" | "deny"

export function deploymentOperatorsGate(options: {
  root: boolean
  ownAccountsLoading: boolean
  ownAccountsTeam: boolean
}): DeploymentOperatorsGate {
  if (!options.root) return "deny"
  if (options.ownAccountsLoading) return "loading"
  return options.ownAccountsTeam ? "allow" : "deny"
}

export function isDeploymentLandingPending(options: {
  root: boolean
  ownAccountsLoading: boolean
  deploymentConfig: DeploymentConfigAccess
}): boolean {
  return (
    options.root &&
    options.ownAccountsLoading &&
    !canAccessDeploymentConfig(options.deploymentConfig)
  )
}

export function buildDeploymentSections(options: {
  root: boolean
  operators: boolean
  deploymentConfig: DeploymentConfigAccess
  deploymentIncidents: DeploymentConfigAccess
}): AdminNavSection[] {
  const items: AdminNavItem[] = []
  if (canAccessDeploymentConfig(options.deploymentConfig)) {
    items.push({
      title: "Settings",
      href: "/admin/deployment/settings",
      icon: SettingsIcon,
    })
  }
  if (options.operators) {
    items.push({
      title: "Operators",
      href: "/admin/deployment/operators",
      icon: UserShieldIcon,
    })
  }
  if (canAccessDeploymentConfig(options.deploymentIncidents)) {
    items.push({
      title: "Incidents",
      href: "/admin/deployment/ops/incidents",
      icon: AlertIcon,
    })
  }
  if (options.root) {
    items.push({
      title: "Merchants",
      href: "/admin/deployment/merchants",
      icon: StoreIcon,
    })
  }
  return items.length ? [{ label: "Deployment", items }] : []
}

function flattenedSettingsItems(
  billing: NonNullable<ReturnType<typeof useBillingNav>>
): AdminNavItem[] {
  if (billing.settingsItems?.length) return billing.settingsItems
  if (billing.settings.items?.length) {
    return billing.settings.items.map((sub) => ({
      title: sub.title,
      href: sub.href,
      icon: sub.href.endsWith("/psps")
        ? CreditCardIcon
        : sub.href.endsWith("/tax")
          ? TaxesIcon
          : SettingsIcon,
    }))
  }
  return [billing.settings]
}

export function buildMerchantSections(
  team: AdminNavSection,
  billing?: ReturnType<typeof useBillingNav>
): AdminNavSection[] {
  return [
    ...(billing ? [{ label: "Billing", items: billing.items }] : []),
    ...(team.items.length ? [team] : []),
    ...(billing
      ? [{ label: "Settings", items: flattenedSettingsItems(billing) }]
      : []),
  ]
}
