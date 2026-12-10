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
import type { PSP } from "#orck/wire"

import { indexColumns } from "./lib"

const PAYMENTS_BY_PSP_QUERY: QueryMetricsParams = {
  measures: ["payments"],
  by: ["psp"],
  range: { last: "12m" },
}

const LIVE_ENVIRONMENTS = new Set(["live", "mainnet"])

function activeLivePSPs(psps: PSP[]): PSP[] {
  const active = psps.filter((p) => !p.archived && p.open_obligations > 0)
  const live = active.filter((p) => LIVE_ENVIRONMENTS.has(p.environment))
  return live.length > 0 ? live : active
}

function paymentsByPSP(result: MetricsResult | undefined): Map<string, number> {
  const counts = new Map<string, number>()
  if (!result) return counts
  const idx = indexColumns(result.columns)
  const pspIdx = idx.dims.find((d) => d.name === "psp")?.index ?? -1
  const countIdx = idx.measures.find((m) => m.name === "payments")?.index ?? -1
  if (pspIdx < 0 || countIdx < 0) return counts
  for (const row of result.rows) {
    const id = String(row[pspIdx] ?? "")
    const n = Number(row[countIdx] ?? 0)
    if (id && Number.isFinite(n)) counts.set(id, (counts.get(id) ?? 0) + n)
  }
  return counts
}

export interface IncompletePSP {
  id: string
  key: string
  subscriptions: number
  sharePct: number | null
}

// findIncompletePSPs identifies active connected PSPs that hold live
// subscriptions (open_obligations > 0) yet contribute $0 MRR / 0 payments
// while provider catch-up or sync is incomplete.
export function findIncompletePSPs(
  psps: PSP[] | undefined,
  payments: MetricsResult | undefined
): IncompletePSP[] {
  if (!psps || !payments) return []
  const candidates = activeLivePSPs(psps)
  if (candidates.length === 0) return []
  const totalSubs = candidates.reduce((sum, p) => sum + p.open_obligations, 0)
  const paymentCounts = paymentsByPSP(payments)
  const out: IncompletePSP[] = []
  for (const p of candidates) {
    const recordedPayments = paymentCounts.get(p.id) ?? 0
    if (recordedPayments > 0) continue
    const awaitingMRR = (p.freshness.awaiting ?? []).reduce(
      (sum, a) => sum + (Number(a.mrr) || 0),
      0
    )
    if (awaitingMRR > 0) continue
    const syncIncomplete =
      !p.freshness.current || p.freshness.known_through === null
    const multiPspZeroGap = candidates.length > 1 && totalSubs > p.open_obligations
    if (!syncIncomplete && !multiPspZeroGap) continue
    out.push({
      id: p.id,
      key: p.key,
      subscriptions: p.open_obligations,
      sharePct:
        totalSubs > p.open_obligations
          ? Math.round((p.open_obligations / totalSubs) * 100)
          : null,
    })
  }
  return out
}

// DataCompletenessBanner renders a subtle inline note on Overview and Reports
// when an active connected PSP holds live subscriptions that are not yet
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
  const psps = useQuery({
    ...adminQueries.psps(),
    enabled: readable && enabled,
    meta: undefined,
  })
  const hasCandidate = React.useMemo(
    () => activeLivePSPs(psps.data?.data ?? []).length > 0,
    [psps.data]
  )
  const payments = useQuery({
    ...adminQueries.widgetMetrics(PAYMENTS_BY_PSP_QUERY, page),
    enabled: readable && enabled && hasCandidate,
    meta: undefined,
  })
  const incomplete = React.useMemo(
    () => findIncompletePSPs(psps.data?.data, payments.data),
    [psps.data, payments.data]
  )
  if (incomplete.length === 0) return null

  const totalMissing = incomplete.reduce((sum, p) => sum + p.subscriptions, 0)
  const allSubs = activeLivePSPs(psps.data?.data ?? []).reduce(
    (sum, p) => sum + p.open_obligations,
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
          {pspSummary} currently{" "}
          {incomplete.length === 1 ? "contributes" : "contribute"} $0 in
          recorded MRR and payments
          {totalSharePct !== null
            ? ` (~${totalSharePct}% of active subscribers)`
            : ""}
          . Revenue and MRR totals exclude these subscriptions until provider
          catch-up completes.
        </p>
      </div>
      <Link
        to="/settings/psps"
        className="shrink-0 font-medium text-foreground underline underline-offset-4 hover:opacity-80"
      >
        Payment providers
      </Link>
    </div>
  )
}
