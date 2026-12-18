import { useEffect, useState } from "react"
import type { BillingAdminMerchant } from "@openrails/billing-ui/admin"
import type { DeploymentConfigAccess, MerchantPage } from "../config"
import type { AuthClient } from "@openrails/auth-ui/client"
import { transportErrorMessage } from "./recovery"
import { consoleURL } from "./session"

function normalizeDeploymentAccess(
  raw: DeploymentConfigAccess | undefined
): DeploymentConfigAccess {
  if (raw === "read" || raw === "update") return raw
  return "none"
}

export function useMerchantDirectory(auth: AuthClient, subject: string) {
  const [attempt, setAttempt] = useState(0)
  const [result, setResult] = useState<{
    auth: AuthClient
    subject: string
    attempt: number
    merchants: BillingAdminMerchant[]
    root: boolean
    deploymentConfig: DeploymentConfigAccess
    deploymentIncidents: DeploymentConfigAccess
    deploymentBreakerReset: boolean
    error?: Error
  }>()
  useEffect(() => {
    const abort = new AbortController()
    async function read() {
      const merchants: BillingAdminMerchant[] = []
      const cursors = new Set<string>()
      let cursor: string | null = null
      let root: boolean
      let deploymentConfig: DeploymentConfigAccess
      let deploymentIncidents: DeploymentConfigAccess
      let deploymentBreakerReset: boolean
      do {
        const url = new URL(consoleURL("/merchants"))
        if (cursor) url.searchParams.set("cursor", cursor)
        const response = await auth.authFetch(url.href, {
          signal: abort.signal,
        })
        if (!response.ok)
          throw new Error(
            transportErrorMessage({ status: response.status }) ??
              `Merchant directory failed (${response.status}).`
          )
        const page = (await response.json()) as MerchantPage
        merchants.push(...page.data)
        root = page.root
        deploymentConfig = normalizeDeploymentAccess(page.deployment_config)
        deploymentIncidents = normalizeDeploymentAccess(
          page.deployment_incidents
        )
        deploymentBreakerReset = page.deployment_breaker_reset === true
        cursor = page.next_cursor
        if (cursor && cursors.has(cursor))
          throw new Error("Merchant directory repeated a page.")
        if (cursor) cursors.add(cursor)
      } while (cursor)
      if (!abort.signal.aborted)
        setResult({
          auth,
          subject,
          attempt,
          merchants,
          root,
          deploymentConfig,
          deploymentIncidents,
          deploymentBreakerReset,
        })
    }
    void read().catch((error: unknown) => {
      if (!abort.signal.aborted) {
        const transport = transportErrorMessage(error)
        setResult({
          auth,
          subject,
          attempt,
          merchants: [],
          root: false,
          deploymentConfig: "none",
          deploymentIncidents: "none",
          deploymentBreakerReset: false,
          error: transport
            ? new Error(transport)
            : error instanceof Error
              ? error
              : new Error(String(error)),
        })
      }
    })
    return () => abort.abort()
  }, [auth, subject, attempt])
  // A re-read keeps the last answer until its own arrives.
  const current =
    result?.auth === auth && result.subject === subject ? result : undefined
  return {
    data: current,
    pending: current?.attempt !== attempt,
    retry: () => setAttempt((value) => value + 1),
  }
}
