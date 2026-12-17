import { useMemo } from "react"
import {
  BillingAdminPages,
  BillingAdminProvider,
  type AdminAccess,
  type BillingAdminAuth,
  type BillingAdminNavigation,
} from "@openrails/billing-ui/admin"
import type { DeploymentConfigAccess } from "../config"

export interface DeploymentIncidentsPageProps {
  apiBaseUrl: string
  auth: BillingAdminAuth
  access: DeploymentConfigAccess
  breakerReset: boolean
  navigation: BillingAdminNavigation
  theme: "light" | "dark"
}

// DeploymentIncidentsPage serves the billing console's incident pages for the
// deployment's own incidents, with no merchant: they read and act through
// /v1/deployment/incidents, which root's configuration access governs.
export function DeploymentIncidentsPage({
  apiBaseUrl,
  auth,
  access,
  breakerReset,
  navigation,
  theme,
}: DeploymentIncidentsPageProps) {
  const incidentAccess = useMemo<AdminAccess>(
    () => ({
      admin: "none",
      catalog: "none",
      merchant_config: "none",
      pending_actions: "none",
      metrics: false,
      deployment_incidents: access,
      hold_resets: {
        merchant_breaker: false,
        merchant_erasures: false,
        deployment_breaker: breakerReset,
      },
      scope_id: "",
      catalog_source: "dashboard",
      application_permissions: [],
    }),
    [access, breakerReset]
  )
  const appearance = useMemo(() => ({ theme }), [theme])
  return (
    <BillingAdminProvider
      baseUrl={`${apiBaseUrl.replace(/\/$/, "")}/deployment`}
      auth={auth}
      basePath="/admin/deployment"
      navigation={navigation}
      access={incidentAccess}
      appearance={appearance}
    >
      <BillingAdminPages />
    </BillingAdminProvider>
  )
}
