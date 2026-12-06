import { useEffect, useState } from "react"
import type { AuthClient } from "@openrails/auth-ui/client"
import type { BillingAdminMerchant } from "@openrails/billing-admin"
import type { BootstrapConfig } from "../config"

type TelemetryRange = "24h" | "7d" | "30d"

const RANGES: readonly { value: TelemetryRange; label: string }[] = [
  { value: "24h", label: "24h" },
  { value: "7d", label: "7d" },
  { value: "30d", label: "30d" },
]

const PSP_OPS_MEASURES = [
  "verification_pressure",
  "verification_pressure_age_seconds",
  "webhook_silence_age_seconds",
  "webhook_rejects",
  "webhook_drift_events",
] as const

type PspOpsMeasure = (typeof PSP_OPS_MEASURES)[number]

interface MetricsColumn {
  name: string
  kind: "time" | "dimension" | "measure"
  unit?: string
}

type MetricsCell = string | number | null

interface MetricsResult {
  range: { from: string; to: string }
  columns: MetricsColumn[]
  rows: MetricsCell[][]
}

interface UnconfirmedEntry {
  currency: string
  amount: string
}

interface OpsTotals {
  verification_pressure: number | null
  verification_pressure_age_seconds: number | null
  webhook_silence_age_seconds: number | null
  webhook_rejects: number | null
  webhook_drift_events: number | null
}

interface BreakdownRow extends OpsTotals {
  rail: string
  psp: string
  pspLabel: string
}

interface TelemetryData {
  unconfirmed: UnconfirmedEntry[]
  totals: OpsTotals
  breakdown: BreakdownRow[]
  rangeFrom?: string
  rangeTo?: string
}

class TelemetryError extends Error {
  status: number
  constructor(status: number, message: string) {
    super(message)
    this.status = status
  }
}

function asNumber(cell: MetricsCell | undefined): number | null {
  if (cell === null || cell === undefined) return null
  const n = typeof cell === "number" ? cell : Number(cell)
  return Number.isFinite(n) ? n : null
}

function formatCount(value: number | null): string {
  return value === null ? "—" : Math.round(value).toLocaleString()
}

function formatDuration(seconds: number | null): string {
  if (seconds === null) return "—"
  if (seconds <= 0) return "0s"
  if (seconds < 60) return `${Math.round(seconds)}s`
  if (seconds < 3600) return `${Math.round(seconds / 60)}m`
  if (seconds < 86400)
    return `${(seconds / 3600).toLocaleString(undefined, { maximumFractionDigits: 1 })}h`
  return `${(seconds / 86400).toLocaleString(undefined, { maximumFractionDigits: 1 })}d`
}

function formatMoney(amount: string, currency: string): string {
  const n = Number(amount)
  if (currency && Number.isFinite(n)) {
    try {
      return new Intl.NumberFormat(undefined, {
        style: "currency",
        currency,
      }).format(n)
    } catch {
      // Non-ISO currency code; fall through to plain display.
    }
  }
  return currency ? `${amount} ${currency}` : amount
}

function formatRail(rail: string): string {
  return rail ? rail.replaceAll("_", " ") : "—"
}

function csvCell(value: string | number | null | undefined): string {
  const raw = value === null || value === undefined ? "" : String(value)
  const safe = /^[=+\-@\t\r]/.test(raw) ? `'${raw}` : raw
  return /[",\r\n]/.test(safe) ? `"${safe.replaceAll('"', '""')}"` : safe
}

function downloadTelemetryCsv(
  merchant: BillingAdminMerchant,
  range: TelemetryRange,
  data: TelemetryData
) {
  const header = [
    "scope",
    "rail",
    "psp",
    "currency",
    "unconfirmed_mrr",
    ...PSP_OPS_MEASURES,
  ]
  const rows: (string | number | null)[][] = []
  if (data.unconfirmed.length > 0) {
    data.unconfirmed.forEach((entry, index) => {
      rows.push([
        "summary",
        "",
        "",
        entry.currency,
        entry.amount,
        index === 0 ? data.totals.verification_pressure : "",
        index === 0 ? data.totals.verification_pressure_age_seconds : "",
        index === 0 ? data.totals.webhook_silence_age_seconds : "",
        index === 0 ? data.totals.webhook_rejects : "",
        index === 0 ? data.totals.webhook_drift_events : "",
      ])
    })
  } else {
    rows.push([
      "summary",
      "",
      "",
      "",
      "0",
      data.totals.verification_pressure,
      data.totals.verification_pressure_age_seconds,
      data.totals.webhook_silence_age_seconds,
      data.totals.webhook_rejects,
      data.totals.webhook_drift_events,
    ])
  }
  for (const row of data.breakdown) {
    rows.push([
      "psp",
      row.rail,
      row.pspLabel,
      "",
      "",
      row.verification_pressure,
      row.verification_pressure_age_seconds,
      row.webhook_silence_age_seconds,
      row.webhook_rejects,
      row.webhook_drift_events,
    ])
  }
  const body = [
    header.map(csvCell).join(","),
    ...rows.map((r) => r.map(csvCell).join(",")),
  ].join("\r\n")
  const blob = new Blob([body], { type: "text/csv;charset=utf-8" })
  const url = URL.createObjectURL(blob)
  const link = document.createElement("a")
  link.href = url
  link.download = `operator-telemetry-${merchant.slug}-${range}.csv`
  document.body.appendChild(link)
  link.click()
  link.remove()
  URL.revokeObjectURL(url)
}

async function merchantFetch(
  auth: AuthClient,
  config: BootstrapConfig,
  merchant: BillingAdminMerchant,
  path: string,
  init: RequestInit = {}
): Promise<Response> {
  const baseUrl = config.api_base_url.replace(/\/$/, "")
  const url = `${baseUrl}${path}`
  if (config.exchange) {
    if (!auth.resourceFetch)
      throw new Error("Merchant token exchange needs resourceFetch transport.")
    try {
      return await auth.resourceFetch(url, {
        ...init,
        ...config.exchange,
        group: merchant.id,
      })
    } catch (error) {
      if (
        error &&
        typeof error === "object" &&
        "error" in error &&
        error.error === "invalid_target"
      ) {
        throw new TelemetryError(403, "You hold no role at this merchant.")
      }
      throw error
    }
  }
  return auth.authFetch(url, init)
}

async function queryMetrics(
  auth: AuthClient,
  config: BootstrapConfig,
  merchant: BillingAdminMerchant,
  body: Record<string, unknown>,
  signal: AbortSignal
): Promise<MetricsResult> {
  const response = await merchantFetch(auth, config, merchant, "/metrics/query", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
    signal,
  })
  const payload = (await response.json().catch(() => null)) as
    | (MetricsResult & { error?: { message?: string } })
    | null
  if (!response.ok) {
    throw new TelemetryError(
      response.status,
      payload?.error?.message ??
        `Metrics query failed with status ${response.status}.`
    )
  }
  return payload as MetricsResult
}

async function readPSPKeys(
  auth: AuthClient,
  config: BootstrapConfig,
  merchant: BillingAdminMerchant,
  signal: AbortSignal
): Promise<Record<string, string>> {
  try {
    const response = await merchantFetch(auth, config, merchant, "/psps", {
      signal,
    })
    if (!response.ok) return {}
    const payload = (await response.json().catch(() => null)) as {
      data?: { id?: string; key?: string; display_name?: string }[]
    } | null
    const map: Record<string, string> = {}
    for (const psp of payload?.data ?? []) {
      if (psp.id) map[psp.id] = psp.key || psp.display_name || psp.id
    }
    return map
  } catch {
    return {}
  }
}

function columnIndex(result: MetricsResult, name: string): number {
  return result.columns.findIndex((c) => c.name === name)
}

function parseTotals(result: MetricsResult): OpsTotals {
  const row = result.rows[0]
  const pick = (name: PspOpsMeasure): number | null => {
    const i = columnIndex(result, name)
    return i >= 0 && row ? asNumber(row[i]) : null
  }
  return {
    verification_pressure: pick("verification_pressure"),
    verification_pressure_age_seconds: pick("verification_pressure_age_seconds"),
    webhook_silence_age_seconds: pick("webhook_silence_age_seconds"),
    webhook_rejects: pick("webhook_rejects"),
    webhook_drift_events: pick("webhook_drift_events"),
  }
}

function parseUnconfirmed(result: MetricsResult): UnconfirmedEntry[] {
  const currencyIdx = columnIndex(result, "currency")
  const valueIdx = columnIndex(result, "unconfirmed_mrr")
  if (valueIdx < 0) return []
  return result.rows
    .filter((row) => row[valueIdx] !== null && row[valueIdx] !== undefined)
    .map((row) => ({
      currency: currencyIdx >= 0 ? String(row[currencyIdx] ?? "") : "",
      amount: String(row[valueIdx]),
    }))
}

function parseBreakdown(
  result: MetricsResult,
  pspKeys: Record<string, string>
): BreakdownRow[] {
  const railIdx = columnIndex(result, "rail")
  const pspIdx = columnIndex(result, "psp")
  const pick = (row: MetricsCell[], name: PspOpsMeasure): number | null => {
    const i = columnIndex(result, name)
    return i >= 0 ? asNumber(row[i]) : null
  }
  return result.rows
    .map((row) => {
      const rail = railIdx >= 0 ? String(row[railIdx] ?? "") : ""
      const psp = pspIdx >= 0 ? String(row[pspIdx] ?? "") : ""
      return {
        rail,
        psp,
        pspLabel: psp ? (pspKeys[psp] ?? psp) : "—",
        verification_pressure: pick(row, "verification_pressure"),
        verification_pressure_age_seconds: pick(
          row,
          "verification_pressure_age_seconds"
        ),
        webhook_silence_age_seconds: pick(row, "webhook_silence_age_seconds"),
        webhook_rejects: pick(row, "webhook_rejects"),
        webhook_drift_events: pick(row, "webhook_drift_events"),
      }
    })
    .sort(
      (a, b) =>
        a.rail.localeCompare(b.rail) || a.pspLabel.localeCompare(b.pspLabel)
    )
}

export interface OperatorTelemetryPageProps {
  auth: AuthClient
  config: BootstrapConfig
  merchant?: BillingAdminMerchant
}

export function OperatorTelemetryPage({
  auth,
  config,
  merchant,
}: OperatorTelemetryPageProps) {
  const [range, setRange] = useState<TelemetryRange>("7d")
  const [attempt, setAttempt] = useState(0)
  const [state, setState] = useState<{
    key: string
    data?: TelemetryData
    error?: Error
  }>()

  const requestKey = merchant ? `${merchant.id}:${range}:${attempt}` : ""

  useEffect(() => {
    if (!merchant) return
    const abort = new AbortController()
    const { signal } = abort
    async function load(target: BillingAdminMerchant) {
      const [unconfirmedRes, totalsRes, breakdownRes, pspKeys] =
        await Promise.all([
          queryMetrics(
            auth,
            config,
            target,
            {
              measures: ["unconfirmed_mrr"],
              by: ["currency"],
              range: { last: range },
            },
            signal
          ),
          queryMetrics(
            auth,
            config,
            target,
            {
              measures: [...PSP_OPS_MEASURES],
              range: { last: range },
            },
            signal
          ),
          queryMetrics(
            auth,
            config,
            target,
            {
              measures: [...PSP_OPS_MEASURES],
              by: ["rail", "psp"],
              range: { last: range },
            },
            signal
          ),
          readPSPKeys(auth, config, target, signal),
        ])
      if (signal.aborted) return
      setState({
        key: requestKey,
        data: {
          unconfirmed: parseUnconfirmed(unconfirmedRes),
          totals: parseTotals(totalsRes),
          breakdown: parseBreakdown(breakdownRes, pspKeys),
          rangeFrom: totalsRes.range?.from,
          rangeTo: totalsRes.range?.to,
        },
      })
    }
    void load(merchant).catch((error: unknown) => {
      if (signal.aborted) return
      setState({
        key: requestKey,
        error: error instanceof Error ? error : new Error(String(error)),
      })
    })
    return () => abort.abort()
  }, [auth, config, merchant, range, attempt, requestKey])

  if (!merchant) {
    return (
      <section className="console-section">
        <h1>Operator telemetry</h1>
        <p className="console-description">
          Choose a merchant from the sidebar to inspect its provider
          verification and webhook health signals.
        </p>
      </section>
    )
  }

  const current = state?.key === requestKey ? state : undefined
  const loading = !current
  const data = current?.data
  const error = current?.error
  const forbidden = error instanceof TelemetryError && error.status === 403

  return (
    <section className="console-section telemetry-page">
      <div className="telemetry-header">
        <div>
          <h1>Operator telemetry</h1>
          <p className="console-description">
            Provider verification and webhook health signals for{" "}
            <strong>{merchant.display_name || merchant.slug}</strong>. Visible only to
            server operators with <code>root:metrics:read</code>.
          </p>
        </div>
        <div className="telemetry-controls">
          <div className="telemetry-range" role="group" aria-label="Time range">
            {RANGES.map((item) => (
              <button
                key={item.value}
                type="button"
                className="telemetry-range-btn"
                aria-pressed={range === item.value}
                onClick={() => setRange(item.value)}
              >
                {item.label}
              </button>
            ))}
          </div>
          <button
            type="button"
            className="telemetry-btn"
            onClick={() => setAttempt((n) => n + 1)}
            disabled={loading}
          >
            Refresh
          </button>
          <button
            type="button"
            className="telemetry-btn"
            disabled={!data}
            onClick={() => data && downloadTelemetryCsv(merchant, range, data)}
          >
            Download CSV
          </button>
        </div>
      </div>

      {loading && (
        <p role="status" className="console-description">
          Loading operator telemetry…
        </p>
      )}

      {error && (
        <div role="alert" className="telemetry-alert">
          <p>
            {forbidden
              ? "Missing root:metrics:read permission for operator telemetry."
              : "Could not load operator telemetry."}{" "}
            {error.message}
          </p>
          <button
            type="button"
            className="telemetry-btn"
            onClick={() => setAttempt((n) => n + 1)}
          >
            Try again
          </button>
        </div>
      )}

      {data && (
        <>
          <div className="telemetry-grid">
            <div className="telemetry-card">
              <span className="telemetry-card-label">Unconfirmed MRR</span>
              <div className="telemetry-card-value">
                {data.unconfirmed.length === 0
                  ? "0"
                  : data.unconfirmed.map((entry) => (
                      <div key={entry.currency || "default"}>
                        {formatMoney(entry.amount, entry.currency)}
                      </div>
                    ))}
              </div>
              <span className="telemetry-card-hint">
                MRR on subscriptions awaiting provider confirmation
              </span>
            </div>

            <div className="telemetry-card">
              <span className="telemetry-card-label">
                Verification pressure
              </span>
              <div className="telemetry-card-value">
                {formatCount(data.totals.verification_pressure)}
              </div>
              <span className="telemetry-card-hint">
                Unverified subscriptions past paid-through date
              </span>
            </div>

            <div className="telemetry-card">
              <span className="telemetry-card-label">Oldest unverified</span>
              <div className="telemetry-card-value">
                {formatDuration(data.totals.verification_pressure_age_seconds)}
              </div>
              <span className="telemetry-card-hint">
                Longest wait past paid-through for provider verification
              </span>
            </div>

            <div className="telemetry-card">
              <span className="telemetry-card-label">Webhook silence</span>
              <div className="telemetry-card-value">
                {formatDuration(data.totals.webhook_silence_age_seconds)}
              </div>
              <span className="telemetry-card-hint">
                Time since the last signature-verified inbound webhook
              </span>
            </div>

            <div className="telemetry-card">
              <span className="telemetry-card-label">
                Webhook rejects ({range})
              </span>
              <div className="telemetry-card-value">
                {formatCount(data.totals.webhook_rejects)}
              </div>
              <span className="telemetry-card-hint">
                Inbound webhooks rejected for bad signature or source
              </span>
            </div>

            <div className="telemetry-card">
              <span className="telemetry-card-label">
                Webhook drift ({range})
              </span>
              <div className="telemetry-card-value">
                {formatCount(data.totals.webhook_drift_events)}
              </div>
              <span className="telemetry-card-hint">
                Provider changes discovered only by pull reconciliation
              </span>
            </div>
          </div>

          <div className="telemetry-panel">
            <h2>Breakdown by rail and PSP</h2>
            {data.breakdown.length === 0 ? (
              <p className="console-description">
                No per-provider telemetry recorded in this window.
              </p>
            ) : (
              <div className="telemetry-table-wrap">
                <table className="telemetry-table">
                  <thead>
                    <tr>
                      <th>Rail</th>
                      <th>PSP</th>
                      <th className="telemetry-num">Verification pressure</th>
                      <th className="telemetry-num">Oldest unverified</th>
                      <th className="telemetry-num">Webhook silence</th>
                      <th className="telemetry-num">Webhook rejects</th>
                      <th className="telemetry-num">Webhook drift</th>
                    </tr>
                  </thead>
                  <tbody>
                    {data.breakdown.map((row) => (
                      <tr key={`${row.rail}|${row.psp}`}>
                        <td>{formatRail(row.rail)}</td>
                        <td>{row.pspLabel}</td>
                        <td className="telemetry-num">
                          {formatCount(row.verification_pressure)}
                        </td>
                        <td className="telemetry-num">
                          {formatDuration(
                            row.verification_pressure_age_seconds
                          )}
                        </td>
                        <td className="telemetry-num">
                          {formatDuration(row.webhook_silence_age_seconds)}
                        </td>
                        <td className="telemetry-num">
                          {formatCount(row.webhook_rejects)}
                        </td>
                        <td className="telemetry-num">
                          {formatCount(row.webhook_drift_events)}
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </div>
        </>
      )}
    </section>
  )
}
