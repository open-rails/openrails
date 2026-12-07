import { useQuery } from "@tanstack/react-query"

import { useAdminServices } from "#orba/context"
import { Link } from "#orba/router"
import { AdminMessage, useAdminUI } from "#orba/ui-context"
import type {
  DisputeStanding,
  MetricsPage,
  MetricsResult,
  QueryMetricsParams,
} from "#orba/lib/api/metrics"
import { cn } from "#orba/lib/utils"

import { indexColumns } from "./lib"
import { LEVELS, PROGRAMS } from "./programs"
import { usePSPKeys } from "./widget-viz"

const CARD_TESTERS_QUERY: QueryMetricsParams = {
  measures: ["card_testers"],
  range: { last: "7d" },
}

const PROCESSING_ERRORS_24H_QUERY: QueryMetricsParams = {
  measures: ["processing_error_rate", "attempts"],
  range: { last: "24h" },
}

const PROCESSING_ERROR_ALERT_THRESHOLD = 0.02

const percent = (ratio: number) => `${(ratio * 100).toFixed(2)}%`

function cardTesterCount(result: MetricsResult | undefined): number {
  if (!result) return 0
  const m = indexColumns(result.columns).measures.find(
    (c) => c.name === "card_testers"
  )
  if (!m) return 0
  const n = Number(result.rows[0]?.[m.index] ?? 0)
  return Number.isFinite(n) && n > 0 ? n : 0
}

function processingErrorSignal(
  result: MetricsResult | undefined
): { rate: number; attempts: number } | null {
  if (!result) return null
  const idx = indexColumns(result.columns)
  const rateCol = idx.measures.find((c) => c.name === "processing_error_rate")
  const volCol = idx.measures.find((c) => c.name === "attempts")
  if (!rateCol || !volCol) return null
  const row = result.rows[0]
  if (!row) return null
  const rawRate = row[rateCol.index]
  const rawAttempts = row[volCol.index]
  if (rawRate === null || rawAttempts === null) return null
  const rate = Number(rawRate)
  const attempts = Number(rawAttempts)
  if (
    !Number.isFinite(rate) ||
    !Number.isFinite(attempts) ||
    attempts <= 0 ||
    rate <= PROCESSING_ERROR_ALERT_THRESHOLD
  )
    return null
  return { rate, attempts }
}

function isSevere(standing: DisputeStanding): boolean {
  return standing.level === "excessive" || standing.level === "high_excessive"
}

// PaymentHealthAlert surfaces a compact banner on the Dashboard Overview only
// when a dispute program threshold trips (warning/excessive/high_excessive),
// suspected card testing occurred in the trailing 7 days, or the trailing 24h
// processing error rate exceeds 2% with non-zero volume. Renders null when
// healthy, loading, or empty.
export function PaymentHealthAlert({
  page,
  enabled = true,
}: {
  page?: MetricsPage
  enabled?: boolean
} = {}) {
  const { adminQueries } = useAdminServices()
  const { text: adminText } = useAdminUI()
  const programs = useQuery({
    ...adminQueries.disputePrograms(),
    meta: undefined,
  })
  const testers = useQuery({
    ...adminQueries.widgetMetrics(CARD_TESTERS_QUERY, page),
    enabled,
    meta: undefined,
  })
  const processingErrorsQuery = useQuery({
    ...adminQueries.widgetMetrics(PROCESSING_ERRORS_24H_QUERY, page),
    enabled,
    meta: undefined,
  })
  const tripped = (programs.data?.data ?? []).filter((s) => s.level !== "none")
  const pspKey = usePSPKeys(tripped.length > 0)
  const cardTesters = cardTesterCount(testers.data)
  const processingErrors = processingErrorSignal(processingErrorsQuery.data)

  if (tripped.length === 0 && cardTesters === 0 && !processingErrors)
    return null

  const severe = tripped.some(isSevere) || processingErrors !== null
  const signals: string[] = tripped.map(
    (s) =>
      `${pspKey(s.psp_id)} · ${PROGRAMS[s.program]} (${adminText(LEVELS[s.level])} · ${percent(s.ratio)})`
  )
  if (processingErrors) {
    signals.push(
      `${percent(processingErrors.rate)} ${adminText("processing error rate in the last 24 hours")}`
    )
  }
  if (cardTesters > 0) {
    signals.push(
      `${cardTesters.toLocaleString()} ${adminText(
        cardTesters === 1
          ? "suspected card tester in the last 7 days"
          : "suspected card testers in the last 7 days"
      )}`
    )
  }

  return (
    <div
      role="alert"
      data-testid="payment-health-alert"
      data-alert="payment-health"
      className={cn(
        "flex flex-wrap items-center justify-between gap-x-4 gap-y-2 rounded-lg border px-4 py-2.5 text-sm",
        severe
          ? "border-failed/40 bg-failed-surface text-failed"
          : "border-held/40 bg-held-surface text-held"
      )}
    >
      <div className="flex min-w-0 flex-wrap items-baseline gap-x-2 gap-y-0.5">
        <span className="font-semibold">
          <AdminMessage id={"Payment health alert:"} />
        </span>
        <span className="tabular-nums">{signals.join(" · ")}</span>
      </div>
      <Link
        to={processingErrors ? "/payments/health?last=24h" : "/payments/health"}
        className="shrink-0 font-medium underline underline-offset-4 hover:opacity-80"
      >
        <AdminMessage id={"Review payment health"} />
      </Link>
    </div>
  )
}
