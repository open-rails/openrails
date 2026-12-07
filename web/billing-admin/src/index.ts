import "./index.css"

export {
  BillingAdmin,
  BillingAdminProvider,
  BillingAdminPages,
  BillingNotifications,
  BillingPageSkeleton,
  useBillingNav,
} from "./billing-admin"
export { billingNav } from "./navigation"
export {
  AdminShell,
  type AdminShellProps,
  type AdminShellAccount,
  type AdminShellDeploymentScope,
  type AdminNavItem,
  type AdminNavSection,
} from "./shell/admin-shell"
export {
  AdminConsole,
  useHistoryNavigation,
  type AdminConsoleProps,
  type AdminConsoleSession,
  type AdminConsoleAccountsSection,
  type AdminConsoleBillingContext,
} from "./console"
export type {
  BillingAdminProps,
  BillingAdminAuth,
  BillingAdminMerchant,
  BillingAdminNavigation,
  BillingAdminResource,
  BillingAdminSettingsTab,
} from "./types"

export {
  BillingCustomerSummary,
  billingConfirmWarnings,
  loadBillingConfirmWarnings,
  billingPermissionHelp,
  useBillingAdminAccess,
} from "./summary"
export type {
  BillingCustomerSummaryProps,
  BillingConfirmWarningsOptions,
} from "./summary"
export type { AdminAccess } from "@openrails/billing-ui/wire"

export { billingAdminMessages } from "./messages"
