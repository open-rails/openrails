import * as React from "react"
import { HugeiconsIcon } from "@hugeicons/react"
import { InformationCircleIcon } from "@hugeicons/core-free-icons"
import { useQuery } from "@tanstack/react-query"

import { useAdminServices } from "#orba/context"
import { useMerchantConfig } from "#orba/lib/capabilities"
import { Link } from "#orba/router"
import type {
  MetricsPage,
  MetricsResult,
  QueryMetricsParams,
} from "#orba/lib/api/metrics"
import type { Connection } from "#orck/wire"

import { indexColumns } from "./lib"

const PAYMENTS_BY_PSP_QUERY: QueryMetricsParams = {
  measures: ["payments"],
  by: ["psp"],
  range: { last: "12m" },
}

const LIVE_ENVIRONMENTS = new Set(["live", "mainnet"])

function activeLiveConnections(connections: Connection[]): Connection[] {
  const active = connections.filter(
    (c) => !c.psp.archived && c.active_subscriptions > 0
  )
  const live = active.filter((c) => LIVE_ENVIRONMENTS.has(c.psp.environment))
  return live.length > 0 ? live : active
}

function paymentsByPSP(
  result: MetricsResult | undefined
): Map<string, number | null> {
  const counts = new Map<string, number | null>()
  if (!result) return counts
  const idx = indexColumns(result.columns)
  const pspIdx = idx.dims.find((d) => d.name === "psp")?.index ?? -1
  const countIdx = idx.measures.find((m) => m.name === "payments")?.index ?? -1
  if (pspIdx < 0 || countIdx < 0) return counts
  for (const row of result.rows) {
    const id = String(row[pspIdx] ?? "")
    if (!id) continue
    const raw = row[countIdx]
    if (raw === null || raw === undefined) {
      if (!counts.has(id)) counts.set(id, null)
      continue
    }
    const n = Number(raw)
    if (Number.isFinite(n)) {
      const prev = counts.get(id)
      counts.set(id, (typeof prev === "number" ? prev : 0) + n)
    }
  }
  return counts
}

export interface IncompletePSP {
  id: string
  key: string
  subscriptions: number
  sharePct: number | null
  hasAwaitingMRR: boolean
  paymentsUnknown: boolean
}

// findIncompletePSPs identifies active connected PSPs that hold active
// subscriptions (active_subscriptions > 0) while provider catch-up or sync is
// incomplete (either genuinely 0 recorded payments or a syncing/unknown count).
export function findIncompletePSPs(
  connections: Connection[] | undefined,
  payments: MetricsResult | undefined
): IncompletePSP[] {
  if (!connections || !payments) return []
  const candidates = activeLiveConnections(connections)
  if (candidates.length === 0) return []
  const totalSubs = candidates.reduce(
    (sum, c) => sum + c.active_subscriptions,
    0
  )
  const paymentCounts = paymentsByPSP(payments)
  const out: IncompletePSP[] = []
  for (const c of candidates) {
    const p = c.psp
    const rawCount = paymentCounts.get(p.id)
    const paymentsUnknown = rawCount === null
    const recordedPayments = typeof rawCount === "number" ? rawCount : 0
    if (recordedPayments > 0) continue
    const awaitingMRR = (p.freshness.awaiting ?? []).reduce(
      (sum, a) => sum + (Number(a.mrr) || 0),
      0
    )
    const syncIncomplete =
      !p.freshness.current || p.freshness.known_through === null
    const multiPspZeroGap =
      !paymentsUnknown &&
      candidates.length > 1 &&
      totalSubs > c.active_subscriptions
    if (!syncIncomplete && !multiPspZeroGap) continue
    out.push({
      id: p.id,
      key: p.key,
      subscriptions: c.active_subscriptions,
      sharePct:
        totalSubs > c.active_subscriptions
          ? Math.round((c.active_subscriptions / totalSubs) * 100)
          : null,
      hasAwaitingMRR: awaitingMRR > 0,
      paymentsUnknown,
    })
  }
  return out
}

// DataCompletenessBanner renders a subtle inline note on Overview and Reports
// when an active connected PSP holds active subscriptions that are not yet
// reflected in revenue or MRR totals (0 recorded payments and $0 MRR).
export function DataCompletenessBanner({
  page,
  enabled = true,
}: {
  page?: MetricsPage
  enabled?: boolean
}) {
  const { adminQueries } = useAdminServices()
  const readable = useMerchantConfig()
  // Unlike Ops -> Connections, the banner does not poll: an idle dashboard
  // redraws nothing.
  const connections = useQuery({
    ...adminQueries.connections(),
    refetchInterval: false,
    enabled: readable && enabled,
    meta: undefined,
  })
  const hasCandidate = React.useMemo(
    () => activeLiveConnections(connections.data?.data ?? []).length > 0,
    [connections.data]
  )
  const payments = useQuery({
    ...adminQueries.widgetMetrics(PAYMENTS_BY_PSP_QUERY, page),
    enabled: readable && enabled && hasCandidate,
    meta: undefined,
  })
  const incomplete = React.useMemo(
    () => findIncompletePSPs(connections.data?.data, payments.data),
    [connections.data, payments.data]
  )
  if (incomplete.length === 0) return null

  const totalMissing = incomplete.reduce((sum, p) => sum + p.subscriptions, 0)
  const allSubs = activeLiveConnections(connections.data?.data ?? []).reduce(
    (sum, c) => sum + c.active_subscriptions,
    0
  )
  const totalSharePct =
    allSubs > totalMissing ? Math.round((totalMissing / allSubs) * 100) : null
  const pspSummary = incomplete
    .map(
      (p) =>
        `${p.key} (${p.subscriptions.toLocaleString()} active ${p.subscriptions === 1 ? "subscription" : "subscriptions"})`
    )
    .join(", ")

  const anyHasAwaitingMRR = incomplete.some((p) => p.hasAwaitingMRR)
  const anyPaymentsUnknown = incomplete.some((p) => p.paymentsUnknown)
  return (
    <div
      role="status"
      data-testid="data-completeness-banner"
      className="flex flex-wrap items-center justify-between gap-x-4 gap-y-1.5 rounded-lg border border-border bg-muted/40 px-3.5 py-2 text-xs text-muted-foreground"
    >
      <div className="flex min-w-0 items-start gap-2">
        <HugeiconsIcon
          icon={InformationCircleIcon}
          className="mt-0.5 size-3.5 shrink-0 text-muted-foreground"
          aria-hidden="true"
        />
        <p className="leading-relaxed">
          <span className="font-medium text-foreground">Data completeness:</span>{" "}
          {anyPaymentsUnknown ? (
            <>
              {pspSummary} history is still syncing
              {totalSharePct !== null
                ? ` (~${totalSharePct}% of active subscribers)`
                : ""}
              . Payment, revenue, and MRR totals are partial until provider
              catch-up completes.
            </>
          ) : anyHasAwaitingMRR ? (
            <>
              {pspSummary} currently{" "}
              {incomplete.length === 1 ? "has" : "have"} 0 recorded payments
              {totalSharePct !== null
                ? ` (~${totalSharePct}% of active subscribers)`
                : ""}{" "}
              and incomplete pricing or payment history. Payment, revenue, and
              MRR totals are partial until provider catch-up completes.
            </>
          ) : (
            <>
              {pspSummary} currently{" "}
              {incomplete.length === 1 ? "contributes" : "contribute"} $0 in
              recorded MRR and payments
              {totalSharePct !== null
                ? ` (~${totalSharePct}% of active subscribers)`
                : ""}
              . Revenue and MRR totals are partial until provider catch-up
              completes.
            </>
          )}
        </p>
      </div>
      <Link
        to="/ops/connections"
        className="shrink-0 font-medium text-foreground underline underline-offset-4 hover:opacity-80"
      >
        Connections
      </Link>
    </div>
  )
}
