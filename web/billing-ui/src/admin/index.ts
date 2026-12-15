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
  EnvironmentToggle,
  type AdminShellProps,
  type AdminShellAccount,
  type AdminShellDeploymentScope,
  type AdminNavItem,
  type AdminNavSection,
} from "./shell/admin-shell"
export {
  findPairedMerchant,
  groupMerchantsByPair,
  isTestMerchant,
  merchantEnvironment,
  selectDefaultMerchant,
  switcherMerchantEntries,
  type MerchantPairGroup,
  type MerchantSwitcherEntry,
} from "./lib/environment"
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
  BillingAdminGuard,
  BillingAdminMerchant,
  BillingAdminNavigation,
  BillingAdminResource,
  BillingAdminSettingsTab,
  MerchantEnvironment,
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
export { SecretInput } from "./components/secret-input"
export type { AdminAccess } from "#orck/wire"
