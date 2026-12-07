import * as React from "react"

import { AdminMessage, useAdminUI } from "#orba/ui-context"
import { Badge } from "#orba/components/ui/badge"
import { Button } from "#orba/components/ui/button"

export const NMI_WEBHOOK_EVENTS = [
  "recurring.subscription.add",
  "recurring.subscription.update",
  "recurring.subscription.delete",
  "transaction.sale.success",
  "transaction.sale.failure",
  "transaction.sale.unknown",
  "transaction.refund.success",
  "transaction.refund.failure",
  "transaction.void.success",
  "transaction.void.failure",
  "acu.summary.automaticallyupdated",
  "acu.summary.contactcustomer",
  "acu.summary.closedaccount",
  "chargeback.batch.complete",
] as const

export type PSPWebhookAccount = {
  gateway_id?: string
  account_id?: string
  client_accnum?: string
  client_subacc?: string
}

export function pspWebhookAccount(
  psp: PSPWebhookAccount,
  fallback?: PSPWebhookAccount
): PSPWebhookAccount {
  return {
    gateway_id:
      psp.gateway_id?.trim() || fallback?.gateway_id?.trim() || undefined,
    account_id:
      psp.account_id?.trim() || fallback?.account_id?.trim() || undefined,
    client_accnum:
      psp.client_accnum?.trim() || fallback?.client_accnum?.trim() || undefined,
    client_subacc:
      psp.client_subacc?.trim() || fallback?.client_subacc?.trim() || undefined,
  }
}

export function railSupportsWebhookSetup(rail: string): boolean {
  return buildPSPWebhookUrl(rail, "https://example.invalid", {}) !== null
}

export type WebhookPublicUrlIssue =
  | { kind: "unset" }
  | { kind: "invalid" }
  | { kind: "loopback"; base: string }
  | { kind: "insecure"; base: string }

function normalizeBaseUrl(raw?: string): string {
  return (raw ?? "").trim().replace(/\/+$/, "")
}

function isLoopbackHost(hostname: string): boolean {
  const host = hostname.toLowerCase().replace(/^\[|\]$/g, "")
  return (
    host === "localhost" ||
    host.endsWith(".localhost") ||
    host === "::1" ||
    host === "::" ||
    host === "0:0:0:0:0:0:0:1" ||
    host === "0:0:0:0:0:0:0:0" ||
    host === "0.0.0.0" ||
    /^127\.\d{1,3}\.\d{1,3}\.\d{1,3}$/.test(host) ||
    /^::ffff:7f[0-9a-f]{2}:[0-9a-f]{1,4}$/.test(host) ||
    /^::ffff:127\.\d{1,3}\.\d{1,3}\.\d{1,3}$/.test(host)
  )
}

export function webhookPublicUrlIssue(
  publicUrl?: string
): WebhookPublicUrlIssue | null {
  const base = normalizeBaseUrl(publicUrl)
  if (!base) {
    return { kind: "unset" }
  }
  let parsed: URL
  try {
    parsed = new URL(base)
  } catch {
    return { kind: "invalid" }
  }
  if (
    (parsed.protocol !== "http:" && parsed.protocol !== "https:") ||
    parsed.username !== "" ||
    parsed.password !== "" ||
    parsed.search !== "" ||
    parsed.hash !== "" ||
    base.includes("?") ||
    base.includes("#")
  ) {
    return { kind: "invalid" }
  }
  if (isLoopbackHost(parsed.hostname)) {
    return { kind: "loopback", base }
  }
  if (parsed.protocol !== "https:") {
    return { kind: "insecure", base }
  }
  return null
}

function encodeSegmentOrPlaceholder(
  value: string | undefined,
  placeholder: string
): string {
  const trimmed = value?.trim()
  return trimmed ? encodeURIComponent(trimmed) : placeholder
}

export function buildPSPWebhookUrl(
  rail: string,
  publicUrl: string | undefined,
  account: PSPWebhookAccount
): string | null {
  const issue = webhookPublicUrlIssue(publicUrl)
  const prefix =
    issue?.kind === "invalid"
      ? "{public_url}"
      : normalizeBaseUrl(publicUrl) || "{public_url}"
  switch (rail) {
    case "nmi": {
      const gatewayId = encodeSegmentOrPlaceholder(
        account.gateway_id,
        "<gateway_id>"
      )
      return `${prefix}/v1/webhooks/nmi/${gatewayId}`
    }
    case "ccbill": {
      const accnum = encodeSegmentOrPlaceholder(
        account.client_accnum,
        "<client_accnum>"
      )
      const subacc = encodeSegmentOrPlaceholder(
        account.client_subacc,
        "<client_subacc>"
      )
      return `${prefix}/v1/webhooks/ccbill/${accnum}-${subacc}/<webhook-token>`
    }
    case "stripe": {
      const accountId = encodeSegmentOrPlaceholder(
        account.account_id,
        "<account_id>"
      )
      return `${prefix}/v1/webhooks/stripe/${accountId}`
    }
    default:
      return null
  }
}

async function copyTextToClipboard(value: string): Promise<boolean> {
  if (typeof navigator !== "undefined" && navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(value)
      return true
    } catch {
      // Fall through to execCommand fallback for non-HTTPS or restricted contexts.
    }
  }
  if (typeof document !== "undefined" && document.body) {
    const textarea = document.createElement("textarea")
    textarea.value = value
    textarea.readOnly = true
    textarea.style.position = "fixed"
    textarea.style.opacity = "0"
    textarea.style.pointerEvents = "none"
    document.body.appendChild(textarea)
    try {
      textarea.select()
      return document.execCommand("copy")
    } catch {
      return false
    } finally {
      document.body.removeChild(textarea)
    }
  }
  return false
}

function WebhookPublicUrlWarning({ issue }: { issue: WebhookPublicUrlIssue }) {
  switch (issue.kind) {
    case "unset":
      return (
        <AdminMessage
          id={
            "Deployment public_url is not set. Configure a publicly reachable HTTPS public_url so payment providers can deliver webhooks."
          }
        />
      )
    case "invalid":
      return (
        <AdminMessage
          id={
            "Deployment public_url is not a valid URL. Configure a publicly reachable HTTPS public_url so payment providers can deliver webhooks."
          }
        />
      )
    case "loopback":
      return (
        <>
          <AdminMessage
            id={"Deployment public_url points to a loopback address ("}
          />
          <code className="font-mono break-all">{issue.base}</code>
          <AdminMessage
            id={
              "). Payment providers cannot reach localhost unless exposed through a public HTTPS URL or tunnel."
            }
          />
        </>
      )
    case "insecure":
      return (
        <>
          <AdminMessage id={"Deployment public_url does not use HTTPS ("} />
          <code className="font-mono break-all">{issue.base}</code>
          <AdminMessage
            id={
              "). Payment providers require a publicly reachable HTTPS webhook URL."
            }
          />
        </>
      )
  }
}

export function PSPWebhookSetup({
  rail,
  publicUrl,
  publicUrlLoading = false,
  account,
}: {
  rail: string
  publicUrl?: string
  publicUrlLoading?: boolean
  account: PSPWebhookAccount
}) {
  const { text } = useAdminUI()
  const url = buildPSPWebhookUrl(rail, publicUrl, account)
  const [copiedUrl, setCopiedUrl] = React.useState<string | null>(null)
  const [copyFailedUrl, setCopyFailedUrl] = React.useState<string | null>(null)
  const resetTimer = React.useRef<ReturnType<typeof setTimeout> | null>(null)

  React.useEffect(() => {
    return () => {
      if (resetTimer.current !== null) {
        clearTimeout(resetTimer.current)
      }
    }
  }, [])

  if (!url) return null

  const copied = copiedUrl === url
  const copyFailed = copyFailedUrl === url
  const issue = webhookPublicUrlIssue(publicUrl)
  const showWarning = Boolean(
    issue && !(publicUrlLoading && issue.kind === "unset")
  )

  const handleCopy = async () => {
    const ok = await copyTextToClipboard(url)
    if (resetTimer.current !== null) {
      clearTimeout(resetTimer.current)
      resetTimer.current = null
    }
    if (ok) {
      setCopyFailedUrl(null)
      setCopiedUrl(url)
      resetTimer.current = setTimeout(() => {
        setCopiedUrl((current) => (current === url ? null : current))
        resetTimer.current = null
      }, 2000)
    } else {
      setCopiedUrl(null)
      setCopyFailedUrl(url)
    }
  }

  return (
    <section
      className="grid gap-2.5 rounded-lg border bg-muted/40 p-3"
      data-testid="psp-webhook-setup"
      data-rail={rail}
    >
      <div className="flex items-center justify-between gap-2">
        <span className="text-xs font-medium">
          <AdminMessage id={"Webhook URL"} />
        </span>
        <Badge variant="secondary" className="font-mono text-[11px]">
          POST
        </Badge>
      </div>
      <div className="flex items-center gap-2 rounded-md border bg-background px-2.5 py-2">
        <code
          className="min-w-0 flex-1 font-mono text-xs break-all select-all"
          data-testid="psp-webhook-url"
        >
          {url}
        </code>
        <Button
          type="button"
          size="sm"
          variant="outline"
          onClick={() => void handleCopy()}
        >
          {copied ? text("Copied") : text("Copy")}
        </Button>
      </div>
      {copyFailed && (
        <p
          role="status"
          className="text-xs text-destructive"
          data-testid="psp-webhook-copy-error"
        >
          <AdminMessage
            id={
              "Could not copy automatically. Select the URL above and copy it manually."
            }
          />
        </p>
      )}
      {showWarning && issue && (
        <p
          role="alert"
          className="bg-held-surface text-held rounded-md px-2.5 py-1.5 text-xs"
          data-testid="psp-webhook-url-warning"
          data-warning-kind={issue.kind}
        >
          <WebhookPublicUrlWarning issue={issue} />
        </p>
      )}
      {rail === "nmi" && (
        <div className="grid gap-1.5 text-xs text-muted-foreground">
          <p>
            <AdminMessage
              id={
                "In NMI, add a webhook endpoint with this URL, copy its signing key into Webhook signing secret below, and subscribe to all 14 required events:"
              }
            />
          </p>
          <ul
            className="grid grid-cols-1 gap-x-3 gap-y-0.5 font-mono text-[11px] sm:grid-cols-2"
            data-testid="psp-webhook-nmi-events"
          >
            {NMI_WEBHOOK_EVENTS.map((eventType) => (
              <li key={eventType} className="break-all">
                {eventType}
              </li>
            ))}
          </ul>
        </div>
      )}
      {rail === "ccbill" && (
        <p className="text-xs text-muted-foreground">
          <AdminMessage
            id={
              "In CCBill Admin, configure this Webhook URL and replace <webhook-token> with the Webhook token set below (at least 32 characters of A-Z, a-z, 0-9, _ or -). Saved tokens are write-only and never shown again."
            }
          />
        </p>
      )}
      {rail === "stripe" && (
        <p className="text-xs text-muted-foreground">
          <AdminMessage
            id={
              "In Vault mode, OpenRails automatically registers and manages this Stripe webhook endpoint and signing secret when public_url is a reachable HTTPS URL."
            }
          />
        </p>
      )}
    </section>
  )
}
