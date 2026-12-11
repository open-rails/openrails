import { useAdminServices } from "#orba/context"
// The dispute program standings (GET /v1/dispute-programs): each card
// PSP's ratio in each monitoring program for the month holding at, projected
// over the month, against the program's levels.
import { useQuery } from "@tanstack/react-query"
import { Badge } from "#orba/components/ui/badge"
import { Skeleton } from "#orba/components/ui/skeleton"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orba/components/ui/table"
import type { DisputeStanding } from "#orba/lib/api/metrics"
import { errorText } from "#orba/lib/error-text"
import { cn } from "#orba/lib/utils"

import { usePSPKeys } from "./widget-viz"

export const PROGRAMS: Record<DisputeStanding["program"], string> = {
  visa_vamp: "Visa VAMP",
  mastercard_ecp: "Mastercard ECM",
  mastercard_efm: "Mastercard EFM",
  stripe: "Stripe",
  acquirer: "Acquirer limit",
}

export const LEVELS: Record<DisputeStanding["level"], string> = {
  none: "Below",
  warning: "Warning",
  excessive: "Excessive",
  high_excessive: "High excessive",
}

const percent = (ratio: number) => `${(ratio * 100).toFixed(2)}%`

// isDisputeStandingUnmonitored reports when a "none" standing cannot be treated
// as healthy because the PSP has never reported disputes (e.g. webhooks off) or,
// for Mastercard EFM, the rail does not pass through issuer fraud reports.
export function isDisputeStandingUnmonitored(s: DisputeStanding): boolean {
  if (s.level !== "none") return false
  if (!s.disputes_reported) return true
  if (s.program === "mastercard_efm" && !s.fraud_reports_visible) return true
  return false
}

export function unmonitoredReason(s: DisputeStanding): string {
  if (!s.disputes_reported) {
    return "Webhooks off — chargebacks not reported yet"
  }
  return "Fraud reports not passed by this rail"
}

function formatEFMAmount(raw: string): string {
  const n = Number(raw)
  if (!Number.isFinite(n)) return `$${raw}`
  const hasCents = Math.round(n * 100) % 100 !== 0
  return new Intl.NumberFormat("en-US", {
    style: "currency",
    currency: "USD",
    minimumFractionDigits: hasCents ? 2 : 0,
    maximumFractionDigits: hasCents ? 2 : 0,
  }).format(n)
}

function formatCount(raw: string): string {
  const n = Number(raw)
  return Number.isFinite(n) ? n.toLocaleString() : raw
}

// formatProgramFraction renders the numerator/denominator in the program's
// native units: USD currency for Mastercard EFM (FraudAmount), transaction
// counts for every other monitoring program.
export function formatProgramFraction(s: DisputeStanding): string {
  if (s.program === "mastercard_efm") {
    return `${formatEFMAmount(s.count)} / ${formatEFMAmount(s.denominator)}`
  }
  return `${formatCount(s.count)} / ${formatCount(s.denominator)}`
}

// formatProgramWindow names the numerator and denominator windows so merchants
// can tell why Visa VAMP (same-month txns), Mastercard ECM (prior-month txns),
// and Mastercard EFM (prior-month USD volume) have different denominators.
export function formatProgramWindow(
  s: DisputeStanding,
  now = new Date()
): { label: string; detail: string } {
  const d = new Date(s.month)
  if (Number.isNaN(d.getTime())) {
    if (s.program === "mastercard_efm") {
      return { label: "Prior month", detail: "Prior month USD" }
    }
    if (s.program === "mastercard_ecp") {
      return { label: "Prior month", detail: "Prior month sales" }
    }
    return { label: "Same month", detail: "Same month sales" }
  }
  const year = d.getUTCFullYear()
  const monthIdx = d.getUTCMonth()
  const isCurrent =
    year === now.getUTCFullYear() && monthIdx === now.getUTCMonth()
  const fmtMonth = (date: Date) =>
    date.toLocaleDateString("en-US", { month: "short", timeZone: "UTC" })
  const curName = fmtMonth(d)
  const curLabel = isCurrent ? `${curName} MTD` : curName
  const priorDate = new Date(Date.UTC(year, monthIdx - 1, 1))
  const priorName = fmtMonth(priorDate)
  if (s.program === "mastercard_efm") {
    return {
      label: `${curLabel} / ${priorName}`,
      detail: "Prior month USD",
    }
  }
  if (s.program === "mastercard_ecp") {
    return {
      label: `${curLabel} / ${priorName}`,
      detail: "Prior month sales",
    }
  }
  return {
    label: curLabel,
    detail: "Same month",
  }
}

// The program's levels and their ratios.
function levels(standing: DisputeStanding): string {
  const base = standing.thresholds
    .map((t) => `${LEVELS[t.level]} ${percent(t.ratio)}`)
    .join(" · ")
  if (isDisputeStandingUnmonitored(standing)) {
    return `${unmonitoredReason(standing)}${base ? ` · ${base}` : ""}`
  }
  if (standing.program === "visa_vamp" && !standing.fraud_reports_visible) {
    return `Lower bound (issuer fraud reports not visible on this rail)${base ? ` · ${base}` : ""}`
  }
  return base
}

export function ProgramsView({ at, pspId }: { at?: string; pspId?: string }) {
  const { adminQueries } = useAdminServices()
  const { data, isPending, error } = useQuery({
    ...adminQueries.disputePrograms(at),
    // The widget raises no toast.
    meta: undefined,
  })
  const pspKey = usePSPKeys(true)

  if (isPending)
    return (
      <div className="flex h-full flex-col justify-center gap-2">
        <Skeleton className="h-4 w-full" />
        <Skeleton className="h-4 w-2/3" />
      </div>
    )
  if (error)
    return (
      <div
        className="flex h-full items-center justify-center text-center text-xs text-destructive"
        role="alert"
      >
        {errorText(error).text}
      </div>
    )
  const rows = pspId
    ? data.data.filter((s) => s.psp_id === pspId)
    : data.data
  if (rows.length === 0)
    return (
      <div className="flex h-full min-h-16 items-center justify-center text-sm text-muted-foreground">
        {pspId ? "No dispute programs for this PSP" : "No card PSP connected"}
      </div>
    )
  return (
    <div className="h-full overflow-auto [&>[data-slot=table-container]]:overflow-visible">
      <Table>
        <TableHeader className="sticky top-0 z-10 bg-card [&_th]:bg-card">
          <TableRow className="hover:bg-transparent">
            <TableHead className="text-xs">PSP</TableHead>
            <TableHead className="text-xs">Program</TableHead>
            <TableHead className="text-xs">Window</TableHead>
            <TableHead className="text-right text-xs">So far</TableHead>
            <TableHead className="text-right text-xs">Projected</TableHead>
            <TableHead className="text-xs">Level</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {rows.map((s) => {
            const unmonitored = isDisputeStandingUnmonitored(s)
            const windowInfo = formatProgramWindow(s)
            return (
              <TableRow key={`${s.psp_id}:${s.program}`} title={levels(s)}>
                <TableCell className="text-xs">{pspKey(s.psp_id)}</TableCell>
                <TableCell className="text-xs">{PROGRAMS[s.program]}</TableCell>
                <TableCell className="text-xs">
                  <span className="whitespace-nowrap">{windowInfo.label}</span>
                  <span className="block text-[11px] text-muted-foreground">
                    {windowInfo.detail}
                  </span>
                </TableCell>
                <TableCell className="text-right text-xs tabular-nums">
                  {unmonitored ? (
                    <span className="text-muted-foreground">—</span>
                  ) : (
                    <>
                      {percent(s.ratio)}{" "}
                      <span className="text-muted-foreground">
                        ({formatProgramFraction(s)})
                      </span>
                    </>
                  )}
                </TableCell>
                <TableCell className="text-right text-xs tabular-nums">
                  {unmonitored ? (
                    <span className="text-muted-foreground">—</span>
                  ) : (
                    percent(s.projected_ratio)
                  )}
                </TableCell>
                <TableCell className="text-xs">
                  {unmonitored ? (
                    <div className="flex flex-col items-start gap-0.5">
                      <Badge
                        variant="outline"
                        data-dispute-unmonitored="true"
                        className="border-amber-500/40 bg-amber-500/10 text-amber-700 dark:text-amber-400"
                      >
                        Unmonitored
                      </Badge>
                      <span className="text-[11px] text-muted-foreground">
                        {unmonitoredReason(s)}
                      </span>
                    </div>
                  ) : (
                    <Badge
                      variant={
                        s.level === "none"
                          ? "outline"
                          : s.level === "warning"
                            ? "secondary"
                            : "destructive"
                      }
                      className={cn(
                        s.level === "none" && "text-muted-foreground"
                      )}
                    >
                      {LEVELS[s.level]}
                    </Badge>
                  )}
                </TableCell>
              </TableRow>
            )
          })}
        </TableBody>
      </Table>
    </div>
  )
}
