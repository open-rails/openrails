import * as React from "react"

import { AdminMessage, useAdminUI } from "#orba/ui-context"
import { Badge } from "#orba/components/ui/badge"
import { Button } from "#orba/components/ui/button"

export const CCBILL_DATALINK_SUITE_URL =
  "https://admin.ccbill.com/megamenus/ccbillHome.html#AccountInfo/DataLinkServicesSuite(234)"

export const CCBILL_SUB_ACCOUNT_ADMIN_URL =
  "https://admin.ccbill.com/megamenus/ccbillHome.html#AccountInfo/SubAccountAdmin(subAccountAdmin)"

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

export function generateWebhookToken(): string {
  const bytes = new Uint8Array(30)
  globalThis.crypto.getRandomValues(bytes)
  let binary = ""
  for (let i = 0; i < bytes.length; i++) {
    binary += String.fromCharCode(bytes[i]!)
  }
  return btoa(binary)
    .replaceAll("+", "-")
    .replaceAll("/", "_")
    .replaceAll("=", "")
}

export function buildPSPWebhookUrl(
  rail: string,
  publicUrl: string | undefined,
  account: PSPWebhookAccount,
  ccbillToken?: string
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
      const tokenSegment = encodeSegmentOrPlaceholder(
        ccbillToken,
        "<webhook-token>"
      )
      return `${prefix}/v1/webhooks/ccbill/${accnum}-${subacc}/${tokenSegment}`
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

export async function copyTextToClipboard(value: string): Promise<boolean> {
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
  ccbillToken,
  ccbillTokenConfigured = false,
  ccbillTokenJustRotated = false,
}: {
  rail: string
  publicUrl?: string
  publicUrlLoading?: boolean
  account: PSPWebhookAccount
  ccbillToken?: string
  ccbillTokenConfigured?: boolean
  ccbillTokenJustRotated?: boolean
}) {
  const { text } = useAdminUI()
  const url = buildPSPWebhookUrl(rail, publicUrl, account, ccbillToken)
  const hasCCBillToken = rail === "ccbill" && Boolean(ccbillToken?.trim())
  const showCCBillRotatedAlert = hasCCBillToken && ccbillTokenJustRotated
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
      <div className="flex flex-wrap items-center justify-between gap-2">
        <span className="text-xs font-medium">
          <AdminMessage id={"Webhook URL"} />
        </span>
        <div className="flex items-center gap-2">
          {rail === "ccbill" && (
            <a
              href={CCBILL_SUB_ACCOUNT_ADMIN_URL}
              target="_blank"
              rel="noreferrer"
              className="text-xs font-medium underline underline-offset-4 hover:text-foreground"
              data-testid="ccbill-subaccount-admin-link"
            >
              <AdminMessage id={"CCBill Sub Account Admin"} />
            </a>
          )}
          <Badge variant="secondary" className="font-mono text-[11px]">
            POST
          </Badge>
        </div>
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
      {rail === "ccbill" &&
        (showCCBillRotatedAlert ? (
          <p
            role="alert"
            className="bg-held-surface text-held rounded-md px-2.5 py-1.5 text-xs"
            data-testid="ccbill-webhook-token-revealed"
          >
            <AdminMessage
              id={
                "Action required: paste this new Webhook URL into CCBill Admin › Account Info › Sub Account Admin › select subaccount › Webhooks › Webhook URL (format: JSON, then click Update) within 24 hours, or webhooks will stop being accepted once the previous token expires."
              }
            />
          </p>
        ) : (
          <p className="text-xs text-muted-foreground">
            <AdminMessage
              id={
                hasCCBillToken || ccbillTokenConfigured
                  ? "In CCBill Admin (Account Info › Sub Account Admin › select subaccount › Webhooks › Webhook URL, format: JSON), paste this Webhook URL and click Update."
                  : "Generate a webhook token below to get a complete copyable Webhook URL for CCBill Admin."
              }
            />
          </p>
        ))}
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

export type CCBillDataLinkIPDisplay =
  | { kind: "single"; raw: string; ip: string }
  | { kind: "range"; raw: string; start: string; end: string }
  | { kind: "other"; raw: string }

function parseIPv4ToUint32(raw: string): number | null {
  const parts = raw.split(".")
  if (parts.length !== 4) return null
  let value = 0
  for (const part of parts) {
    if (!/^\d+$/.test(part) || (part.length > 1 && part.startsWith("0"))) {
      return null
    }
    const octet = Number(part)
    if (octet < 0 || octet > 255) return null
    value = ((value << 8) | octet) >>> 0
  }
  return value
}

function uint32ToIPv4(value: number): string {
  return [
    (value >>> 24) & 255,
    (value >>> 16) & 255,
    (value >>> 8) & 255,
    value & 255,
  ].join(".")
}

export function formatCCBillDataLinkIP(entry: string): CCBillDataLinkIPDisplay {
  const raw = entry.trim()
  const slash = raw.indexOf("/")
  if (slash === -1) {
    const num = parseIPv4ToUint32(raw)
    if (num !== null) {
      return { kind: "single", raw, ip: uint32ToIPv4(num) }
    }
    return { kind: "other", raw }
  }
  const addrPart = raw.slice(0, slash)
  const prefixPart = raw.slice(slash + 1)
  const num = parseIPv4ToUint32(addrPart)
  if (num === null || !/^\d+$/.test(prefixPart)) {
    return { kind: "other", raw }
  }
  const bits = Number(prefixPart)
  if (bits < 1 || bits > 32) {
    return { kind: "other", raw }
  }
  if (bits === 32) {
    return { kind: "single", raw, ip: uint32ToIPv4(num) }
  }
  const mask = (0xffffffff << (32 - bits)) >>> 0
  const start = (num & mask) >>> 0
  const end = (start | (~mask >>> 0)) >>> 0
  return {
    kind: "range",
    raw,
    start: uint32ToIPv4(start),
    end: uint32ToIPv4(end),
  }
}

export function CCBillDataLinkSetup({
  outboundIPs,
  outboundIPsSource,
}: {
  outboundIPs?: string[]
  outboundIPsSource?: "configured" | "detected"
}) {
  const { text } = useAdminUI()
  const ips = Array.from(
    new Set((outboundIPs ?? []).map((ip) => ip.trim()).filter(Boolean))
  )
  const isDetected = outboundIPsSource === "detected" && ips.length > 0
  const [copiedValue, setCopiedValue] = React.useState<string | null>(null)
  const [copyFailedKey, setCopyFailedKey] = React.useState<string | null>(null)
  const resetTimer = React.useRef<ReturnType<typeof setTimeout> | null>(null)

  React.useEffect(() => {
    return () => {
      if (resetTimer.current !== null) {
        clearTimeout(resetTimer.current)
      }
    }
  }, [])

  const handleCopy = async (copyKey: string, value: string) => {
    const ok = await copyTextToClipboard(value)
    if (resetTimer.current !== null) {
      clearTimeout(resetTimer.current)
      resetTimer.current = null
    }
    if (ok) {
      setCopyFailedKey(null)
      setCopiedValue(copyKey)
      resetTimer.current = setTimeout(() => {
        setCopiedValue((current) => (current === copyKey ? null : current))
        resetTimer.current = null
      }, 2000)
    } else {
      setCopiedValue(null)
      setCopyFailedKey(copyKey)
    }
  }

  return (
    <section
      className="grid gap-2.5 rounded-lg border bg-muted/40 p-3"
      data-testid="ccbill-datalink-setup"
    >
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex flex-wrap items-center gap-1.5">
          <span className="text-xs font-medium">
            <AdminMessage id={"DataLink IP allowlist & setup"} />
          </span>
          {isDetected && (
            <Badge
              variant="secondary"
              className="text-[10px]"
              data-testid="ccbill-datalink-outbound-ip-source"
            >
              <AdminMessage id={"Detected"} />
            </Badge>
          )}
        </div>
        <a
          href={CCBILL_DATALINK_SUITE_URL}
          target="_blank"
          rel="noreferrer"
          className="text-xs font-medium underline underline-offset-4 hover:text-foreground"
          data-testid="ccbill-datalink-suite-link"
        >
          <AdminMessage id={"CCBill DataLink Services Suite"} />
        </a>
      </div>
      <p className="text-xs text-muted-foreground">
        <AdminMessage
          id={
            "Create a DataLink user and password in CCBill DataLink Services Suite (choose All to reuse one user across subaccounts, or select this specific subaccount) so OpenRails can access your CCBill data via DataLink."
          }
        />{" "}
        <AdminMessage
          id={
            ips.length > 0
              ? "Add the IP address(es) below under Valid IPs (click Enter IP Range for CIDR ranges)."
              : "Add this server's outbound IP address under Valid IPs (or configure outbound_ips in Deployment Settings to display it here)."
          }
        />
      </p>
      {ips.length > 0 && (
        <ul className="grid gap-1.5" data-testid="ccbill-datalink-outbound-ips">
          {ips.map((ip) => {
            const formatted = formatCCBillDataLinkIP(ip)
            if (formatted.kind === "range") {
              const startKey = `${ip}:start`
              const endKey = `${ip}:end`
              const failed =
                copyFailedKey === startKey || copyFailedKey === endKey
              return (
                <li
                  key={ip}
                  className="grid gap-1.5 rounded-md border bg-background p-2.5"
                >
                  <div className="flex items-center justify-between gap-2 text-[11px] text-muted-foreground">
                    <span>
                      <AdminMessage id={"IPv4 range"} />
                      {" · "}
                      <AdminMessage id={"Click Enter IP Range in CCBill."} />
                    </span>
                    <code
                      className="font-mono"
                      data-testid="ccbill-datalink-outbound-ip"
                    >
                      {formatted.raw}
                    </code>
                  </div>
                  <div className="grid gap-1.5 sm:grid-cols-2">
                    <div className="flex items-center gap-2 rounded-md border bg-muted/30 px-2 py-1">
                      <div className="min-w-0 flex-1">
                        <div className="text-[10px] text-muted-foreground">
                          <AdminMessage id={"Start IP"} />
                        </div>
                        <code
                          className="font-mono text-xs break-all select-all"
                          data-testid="ccbill-datalink-start-ip"
                        >
                          {formatted.start}
                        </code>
                      </div>
                      <Button
                        type="button"
                        size="sm"
                        variant="outline"
                        onClick={() =>
                          void handleCopy(startKey, formatted.start)
                        }
                      >
                        {copiedValue === startKey
                          ? text("Copied")
                          : text("Copy")}
                      </Button>
                    </div>
                    <div className="flex items-center gap-2 rounded-md border bg-muted/30 px-2 py-1">
                      <div className="min-w-0 flex-1">
                        <div className="text-[10px] text-muted-foreground">
                          <AdminMessage id={"End IP"} />
                        </div>
                        <code
                          className="font-mono text-xs break-all select-all"
                          data-testid="ccbill-datalink-end-ip"
                        >
                          {formatted.end}
                        </code>
                      </div>
                      <Button
                        type="button"
                        size="sm"
                        variant="outline"
                        onClick={() => void handleCopy(endKey, formatted.end)}
                      >
                        {copiedValue === endKey ? text("Copied") : text("Copy")}
                      </Button>
                    </div>
                  </div>
                  {failed && (
                    <p
                      role="status"
                      className="text-xs text-destructive"
                      data-testid="ccbill-datalink-copy-error"
                    >
                      <AdminMessage
                        id={
                          "Could not copy automatically. Select the IP above and copy it manually."
                        }
                      />
                    </p>
                  )}
                </li>
              )
            }
            const copyValue =
              formatted.kind === "single" ? formatted.ip : formatted.raw
            const copied = copiedValue === ip
            const copyFailed = copyFailedKey === ip
            return (
              <li key={ip} className="grid gap-1">
                <div className="flex items-center gap-2 rounded-md border bg-background px-2.5 py-1.5">
                  <div className="min-w-0 flex-1">
                    <code
                      className="font-mono text-xs break-all select-all"
                      data-testid="ccbill-datalink-outbound-ip"
                    >
                      {copyValue}
                    </code>
                    <p className="text-[11px] text-muted-foreground">
                      <AdminMessage
                        id={
                          formatted.kind === "single"
                            ? "Add under Valid IPs and click Add To Valid IPs."
                            : "CCBill DataLink requires IPv4 addresses or ranges."
                        }
                      />
                    </p>
                  </div>
                  <Button
                    type="button"
                    size="sm"
                    variant="outline"
                    onClick={() => void handleCopy(ip, copyValue)}
                  >
                    {copied ? text("Copied") : text("Copy")}
                  </Button>
                </div>
                {copyFailed && (
                  <p
                    role="status"
                    className="text-xs text-destructive"
                    data-testid="ccbill-datalink-copy-error"
                  >
                    <AdminMessage
                      id={
                        "Could not copy automatically. Select the IP above and copy it manually."
                      }
                    />
                  </p>
                )}
              </li>
            )
          })}
        </ul>
      )}
      {isDetected && (
        <p
          className="text-xs text-muted-foreground"
          data-testid="ccbill-datalink-detected-note"
        >
          <AdminMessage
            id={
              "Detected from this server's current egress. For production, pin static egress IPs in Deployment Settings › Outbound IPs."
            }
          />
        </p>
      )}
      <p className="text-xs text-muted-foreground">
        <AdminMessage
          id={
            "Under Subsystem, enable Datalink Extract and SMS - viewSubscriptionStatus. Refunding, voiding, and canceling subscriptions via DataLink (SMS - cancelSubscription, SMS - refundTransaction, SMS - voidOrRefundTransaction) are optional, but enable them if you can—if any options are unavailable, ask your CCBill account admin or support to enable them."
          }
        />
      </p>
    </section>
  )
}
