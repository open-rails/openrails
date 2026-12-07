import * as React from "react"

import type { BillingClient } from "../client/client"
import type {
  PortalFailureDriver,
  PortalFailureReason,
  PortalFailureSurface,
} from "../client/types"

export type PortalFailureReporter = (
  driver: PortalFailureDriver,
  reason: PortalFailureReason,
  extra?: { pspId?: string }
) => void

/**
 * Returns a fire-and-forget reporter that deduplicates once per
 * `(driver, reason)` per component mount so broken browsers never spam
 * `/v1/me/portal-failures`.
 */
export function usePortalFailureReporter(
  client: BillingClient | undefined,
  opts: {
    surface: PortalFailureSurface
    payableId?: string
    pspId?: string
  }
): PortalFailureReporter {
  const reported = React.useRef(new Set<string>())
  const state = React.useRef({ client, ...opts })
  React.useEffect(() => {
    state.current = { client, ...opts }
  })
  return React.useCallback((driver, reason, extra) => {
    const current = state.current
    if (!current.client) return
    const key = `${driver}:${reason}`
    if (reported.current.has(key)) return
    reported.current.add(key)
    const pspId = extra?.pspId ?? current.pspId
    void current.client.reportPortalFailure({
      ...(current.payableId ? { payable_id: current.payableId } : {}),
      ...(pspId ? { psp_id: pspId } : {}),
      surface: current.surface,
      driver,
      reason,
    })
  }, [])
}
