import * as React from "react"
import type { UseMutationResult } from "@tanstack/react-query"
import type { PSP, UpdatePSPParams } from "#orck/wire"
import { useAdminServices } from "#orba/context"
import { useAdminUI } from "#orba/ui-context"
import { ApiError } from "#orba/lib/api/client"
import { generateWebhookToken } from "./psp-webhook-setup"

export interface WebhookSecretTarget {
  psp: Pick<PSP, "id" | "key" | "rail" | "credentials" | "webhook_secret_ring">
  expectedRevision: number
}

// Shared CCBill token generation/rotation and retiring webhook secret
// revocation actions used by both EditPSPDialog and AddPSPDialog's onboarding
// step. Keeps in-flight refs so dialog dismissal cannot race an active write.
export function usePSPWebhookSecretActions({
  merchant,
  updatePSP,
  isBusyExternal = () => false,
  getSession = () => 0,
  onTokenRotated,
  onSecretRevoked,
  onRevisionMismatch,
}: {
  merchant: string
  updatePSP: UseMutationResult<
    PSP,
    Error,
    { id: string; psp: UpdatePSPParams },
    unknown
  >
  isBusyExternal?: () => boolean
  getSession?: () => number
  onTokenRotated: (updated: PSP, token: string) => void
  onSecretRevoked: (updated: PSP) => void
  onRevisionMismatch: (pspKey: string) => void
}) {
  const { toast, toastApiError, toastStaleEdit, selectedMerchant } =
    useAdminServices()
  const { text } = useAdminUI()

  const [rotatingToken, setRotatingToken] = React.useState(false)
  const [revokingSecretId, setRevokingSecretId] = React.useState<string | null>(
    null
  )
  const rotatingRef = React.useRef(false)
  const revokingRef = React.useRef(false)

  const reset = () => {
    setRotatingToken(false)
    setRevokingSecretId(null)
    rotatingRef.current = false
    revokingRef.current = false
  }

  const isActionInFlight = () => rotatingRef.current || revokingRef.current

  const generateOrRotateCCBillToken = async (
    target: WebhookSecretTarget | null
  ) => {
    if (
      !target ||
      rotatingRef.current ||
      revokingRef.current ||
      rotatingToken ||
      isBusyExternal()
    )
      return
    const session = getSession()
    const { psp, expectedRevision } = target
    const wasConfigured = Boolean(
      psp.credentials?.webhook_token?.configured ||
      psp.webhook_secret_ring?.current
    )
    const token = generateWebhookToken()
    rotatingRef.current = true
    setRotatingToken(true)
    try {
      if ((selectedMerchant() ?? "") !== merchant)
        throw new Error("Merchant changed; reopen this form")
      const updated = await updatePSP.mutateAsync({
        id: psp.id,
        psp: {
          expected_revision: expectedRevision,
          credentials: { webhook_token: token },
        },
      })
      if (getSession() !== session) return
      onTokenRotated(updated, token)
      toast.success(
        wasConfigured
          ? text("Webhook token rotated")
          : text("Webhook token generated")
      )
    } catch (err) {
      if (getSession() !== session) return
      if (err instanceof ApiError && err.revisionMismatch) {
        toastStaleEdit(`PSP ${psp.key}`)
        rotatingRef.current = false
        onRevisionMismatch(psp.key)
        return
      }
      toastApiError(
        err,
        wasConfigured
          ? text("Rotate webhook token")
          : text("Generate webhook token")
      )
    } finally {
      rotatingRef.current = false
      setRotatingToken(false)
      updatePSP.reset()
    }
  }

  const revokeWebhookSecret = async (
    target: WebhookSecretTarget | null,
    secretId: string
  ) => {
    if (
      !target ||
      revokingRef.current ||
      rotatingRef.current ||
      rotatingToken ||
      isBusyExternal()
    )
      return
    const session = getSession()
    const { psp, expectedRevision } = target
    revokingRef.current = true
    setRevokingSecretId(secretId)
    try {
      if ((selectedMerchant() ?? "") !== merchant)
        throw new Error("Merchant changed; reopen this form")
      const updated = await updatePSP.mutateAsync({
        id: psp.id,
        psp: {
          expected_revision: expectedRevision,
          revoke_webhook_secret_id: secretId,
        },
      })
      if (getSession() !== session) return
      onSecretRevoked(updated)
      toast.success(
        psp.rail === "ccbill"
          ? text("Retiring webhook token revoked")
          : text("Retiring webhook secret revoked")
      )
    } catch (err) {
      if (getSession() !== session) return
      if (err instanceof ApiError && err.revisionMismatch) {
        toastStaleEdit(`PSP ${psp.key}`)
        revokingRef.current = false
        onRevisionMismatch(psp.key)
        return
      }
      toastApiError(err, text("Revoke"))
    } finally {
      revokingRef.current = false
      setRevokingSecretId(null)
      updatePSP.reset()
    }
  }

  return {
    rotatingToken,
    revokingSecretId,
    isActionInFlight,
    reset,
    generateOrRotateCCBillToken,
    revokeWebhookSecret,
  }
}
