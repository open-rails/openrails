// Heat-grid visualizations: Cohort retention heatmap and 2-dimension Matrix,
// sharing sticky-column heat-grid layout and cell shading.
import * as React from "react"
import { HugeiconsIcon } from "@hugeicons/react"
import { Download01Icon } from "@hugeicons/core-free-icons"
import { useQuery } from "@tanstack/react-query"

import { useAdminServices } from "#orba/context"
import { Button } from "#orba/components/ui/button"
import { Skeleton } from "#orba/components/ui/skeleton"
import { Tabs, TabsList, TabsTrigger } from "#orba/components/ui/tabs"
import type { MetricsResult, QueryMetricsParams } from "#orba/lib/api/metrics"
import { downloadCsv } from "#orba/lib/csv"

import {
  dimValueLabel,
  formatBucket,
  formatMeasure,
  indexColumns,
  productDim,
  rowCurrency,
  undatedPSPs,
} from "../lib"
import { productName, productOrder, type ShownProduct } from "../products"
import { calendarDate } from "../range"
import { measureLabel } from "../registry"
import { useUnits } from "../units"
import { Empty, heatCellStyle, humanizeColumn, usePlanLabels } from "./shared"

interface HeatCellData {
  key: string
  text: string | null
  title?: string
  share?: number
  cellAttr?: string
  gated?: boolean
}

function formatKnownThroughDate(iso: string, timeZone?: string): string {
  const date = new Date(iso)
  if (Number.isNaN(date.getTime())) return iso
  const opts: Intl.DateTimeFormatOptions = {
    month: "short",
    day: "numeric",
    year: "numeric",
    timeZone: timeZone || "UTC",
  }
  try {
    return new Intl.DateTimeFormat(undefined, opts).format(date)
  } catch {
    return new Intl.DateTimeFormat(undefined, {
      ...opts,
      timeZone: "UTC",
    }).format(date)
  }
}

function parseCohortMonthIndex(cohort: string): number | null {
  const m = /^(\d{4})-(\d{2})$/.exec(cohort)
  if (!m) return null
  return Number(m[1]) * 12 + (Number(m[2]) - 1)
}

// knownThroughMonthIndex returns the calendar month index (year * 12 + month0)
// in timeZone containing knownThrough. A cohort cell whose month index is
// strictly less than this index ended at or before knownThrough; a cell at or
// after it extends past knownThrough and is gated rather than rendered as a
// complete retention figure.
export function knownThroughMonthIndex(
  knownThrough: string | null | undefined,
  timeZone?: string
): number | null {
  if (!knownThrough) return null
  const date = new Date(knownThrough)
  if (Number.isNaN(date.getTime())) return null
  const format = (zone: string) =>
    new Intl.DateTimeFormat("en-CA", {
      timeZone: zone,
      year: "numeric",
      month: "2-digit",
    }).formatToParts(date)
  let parts: Intl.DateTimeFormatPart[]
  try {
    parts = format(timeZone || "UTC")
  } catch {
    parts = format("UTC")
  }
  const year = Number(parts.find((p) => p.type === "year")?.value)
  const month = Number(parts.find((p) => p.type === "month")?.value)
  if (!Number.isFinite(year) || !Number.isFinite(month)) return null
  return year * 12 + (month - 1)
}

// historyKnownFromDate returns the latest non-null history_known_from across
// PSPs with data in result.freshness, or null when no history watermark applies.
export function historyKnownFromDate(result: MetricsResult): string | null {
  let latest: string | null = null
  let latestMs = -Infinity
  for (const f of result.freshness ?? []) {
    if (!f.has_data || !f.history_known_from) continue
    const ms = Date.parse(f.history_known_from)
    if (Number.isFinite(ms) && ms > latestMs) {
      latestMs = ms
      latest = f.history_known_from
    }
  }
  return latest
}

// isCohortBeforeHistory reports whether a YYYY-MM cohort starts before the
// PSP payment history watermark in timeZone.
export function isCohortBeforeHistory(
  cohort: string,
  historyFrom: string | null | undefined,
  timeZone?: string
): boolean {
  if (!historyFrom || !/^\d{4}-\d{2}$/.test(cohort)) return false
  const date = calendarDate(historyFrom, timeZone || "UTC")
  if (!/^\d{4}-\d{2}-\d{2}$/.test(date)) return false
  const historyMonth = date.slice(0, 7)
  if (cohort < historyMonth) return true
  if (cohort > historyMonth) return false
  return date.slice(8, 10) !== "01"
}

interface HeatRowData {
  key: string
  header: string
  size?: string
  cells: HeatCellData[]
}

function HeatGrid({
  corner,
  sizeHeader,
  columns,
  rows,
  stickyHeader = false,
  colClassName = "min-w-10",
}: {
  corner: React.ReactNode
  sizeHeader?: string
  columns: { key: string; label: string }[]
  rows: HeatRowData[]
  stickyHeader?: boolean
  colClassName?: string
}) {
  return (
    <table className="w-full border-separate border-spacing-0.5 text-[0.6875rem] leading-tight tabular-nums">
      <thead className={stickyHeader ? "sticky top-0 z-10 bg-card" : undefined}>
        <tr>
          <th
            className={`sticky left-0 ${stickyHeader ? "z-20" : "z-10"} bg-card py-0.5 pr-2 text-left font-medium whitespace-nowrap text-muted-foreground`}
          >
            {corner}
          </th>
          {sizeHeader ? (
            <th
              className={`${stickyHeader ? "bg-card" : ""} min-w-10 py-0.5 pr-2 text-right font-medium whitespace-nowrap text-muted-foreground`}
              title="Customers who started paying in this cohort"
            >
              {sizeHeader}
            </th>
          ) : null}
          {columns.map((col) => (
            <th
              key={col.key}
              className={`${colClassName} ${stickyHeader ? "bg-card px-1 whitespace-nowrap" : ""} py-0.5 text-center font-medium text-muted-foreground`}
            >
              {col.label}
            </th>
          ))}
        </tr>
      </thead>
      <tbody>
        {rows.map((row) => (
          <tr key={row.key}>
            <th className="sticky left-0 z-10 bg-card py-0.5 pr-2 text-left font-medium whitespace-nowrap">
              {row.header}
            </th>
            {sizeHeader ? (
              <td
                data-cohort-size={row.size ?? ""}
                className="py-0.5 pr-2 text-right whitespace-nowrap text-muted-foreground"
              >
                {row.size ?? "—"}
              </td>
            ) : null}
            {row.cells.map((cell) =>
              cell.text === null ? (
                <td key={cell.key} data-matrix-cell={cell.cellAttr} />
              ) : cell.gated ? (
                <td
                  key={cell.key}
                  data-matrix-cell={cell.cellAttr}
                  data-cohort-gated="true"
                  title={cell.title}
                  className="rounded-sm bg-muted/60 px-1 py-0.5 text-center text-muted-foreground"
                >
                  {cell.text}
                </td>
              ) : (
                <td
                  key={cell.key}
                  data-matrix-cell={cell.cellAttr}
                  title={cell.title}
                  className="rounded-sm px-1 py-0.5 text-center"
                  style={heatCellStyle(cell.share ?? 0)}
                >
                  {cell.text}
                </td>
              )
            )}
          </tr>
        ))}
      </tbody>
    </table>
  )
}

// cohortLtvQuery derives the cumulative-cash-per-customer query matching a
// cohort_retention widget query (same range, currency, and product scope).
function cohortLtvQuery(
  query: QueryMetricsParams | undefined
): QueryMetricsParams | null {
  if (!query || !query.measures.includes("cohort_retention")) return null
  const by = (query.by ?? ["cohort", "months_since_start"]).filter(
    (d) => d !== "basis"
  )
  if (!by.includes("cohort")) by.push("cohort")
  if (!by.includes("months_since_start")) by.push("months_since_start")
  let filters: Record<string, string[]> | undefined
  if (query.filters) {
    const kept = Object.entries(query.filters).filter(([k]) => k !== "basis")
    if (kept.length > 0) filters = Object.fromEntries(kept)
  }
  return {
    measures: ["cohort_ltv", "cohort_members"],
    by,
    range: query.range,
    filters,
  }
}

// cohortSizesQuery fetches each cohort's starting customer count (n) over the
// same range and product scope as a cohort_retention widget.
export function cohortSizesQuery(
  query: QueryMetricsParams | undefined
): QueryMetricsParams | null {
  if (
    !query ||
    (!query.measures.includes("cohort_retention") &&
      !query.measures.includes("cohort_ltv"))
  )
    return null
  const by = (query.by ?? ["cohort"]).filter(
    (d) => d !== "basis" && d !== "months_since_start"
  )
  if (!by.includes("cohort")) by.push("cohort")
  const filters: Record<string, string[]> = { months_since_start: ["0"] }
  if (query.filters) {
    for (const [k, v] of Object.entries(query.filters)) {
      if (k !== "basis" && k !== "months_since_start") filters[k] = v
    }
  }
  return {
    measures: ["cohort_members"],
    by,
    range: query.range,
    filters,
  }
}

function extractCohortSizes(
  result: MetricsResult | undefined,
  currency?: string
): Map<string, number> {
  const out = new Map<string, number>()
  if (!result) return out
  const idx = indexColumns(result.columns)
  const membersCol = idx.measures.find((m) => m.name === "cohort_members")
  const cohortAt = result.columns.findIndex((c) => c.name === "cohort")
  if (!membersCol || cohortAt < 0) return out
  const product = productDim(idx.dims)
  for (const row of result.rows) {
    const c = idx.currency >= 0 ? String(row[idx.currency] ?? "") : ""
    if (currency && c && c !== currency) continue
    const raw = row[membersCol.index]
    if (raw === null || raw === undefined) continue
    const n = Number(raw)
    if (!Number.isFinite(n)) continue
    const p = product ? String(row[product.index] ?? "") : ""
    const key = `${p}|${c}|${row[cohortAt]}`
    if (!out.has(key)) out.set(key, n)
  }
  return out
}

// cohortCsv builds a tabular CSV for a cohort retention or LTV result, leaving
// freshness-gated or history-gated cells blank rather than exporting stale figures.
export function cohortCsv(
  result: MetricsResult,
  basis: string | null,
  currency?: string,
  sizeMap?: Map<string, number>
): { header: string[]; rows: (string | number)[] [] } {
  const idx = indexColumns(result.columns)
  const primary = idx.measures[0]
  const at = (name: string) => result.columns.findIndex((c) => c.name === name)
  const cohortAt = at("cohort")
  const monthAt = at("months_since_start")
  const basisAt = at("basis")
  if (!primary || cohortAt < 0 || monthAt < 0) return { header: [], rows: [] }
  const product = productDim(idx.dims)
  const filtered = result.rows.filter((row) => {
    if (basis !== null && basisAt >= 0 && row[basisAt] !== basis) return false
    const c = idx.currency >= 0 ? String(row[idx.currency] ?? "") : ""
    if (currency && c && c !== currency) return false
    return true
  })
  const span =
    Math.max(...filtered.map((r) => Number(r[monthAt] ?? 0)), 0) + 1
  const ktMonth = knownThroughMonthIndex(result.known_through, result.timezone)
  const isLtv = primary.name === "cohort_ltv"
  const historyFrom = isLtv ? historyKnownFromDate(result) : null
  const sizes = sizeMap?.size
    ? sizeMap
    : extractCohortSizes(result, currency)
  const hasSizes = sizes.size > 0
  const currencies = new Set(
    filtered.map((r) => (idx.currency >= 0 ? String(r[idx.currency] ?? "") : ""))
  )
  const showCur = currencies.size > 1
  const groups = new Map<
    string,
    { product: string; cur: string; cohort: string; cells: Map<number, unknown> }
  >()
  for (const row of filtered) {
    const p = product ? String(row[product.index] ?? "") : ""
    const c = idx.currency >= 0 ? String(row[idx.currency] ?? "") : ""
    const cohort = String(row[cohortAt])
    const key = `${p}|${c}|${cohort}`
    let g = groups.get(key)
    if (!g) {
      g = { product: p, cur: c, cohort, cells: new Map() }
      groups.set(key, g)
    }
    g.cells.set(Number(row[monthAt] ?? 0), row[primary.index])
  }
  const header = [
    ...(showCur ? ["currency"] : []),
    "cohort",
    ...(hasSizes ? ["n"] : []),
    ...Array.from({ length: span }, (_, n) => (n === 0 ? "Month 0" : `+${n}`)),
  ]
  const sorted = [...groups.values()].sort(
    (a, b) => a.cohort.localeCompare(b.cohort) || a.cur.localeCompare(b.cur)
  )
  const rows = sorted.map((g) => {
    const cohortIdx = parseCohortMonthIndex(g.cohort)
    const beforeHistory =
      isLtv && isCohortBeforeHistory(g.cohort, historyFrom, result.timezone)
    const sizeVal = sizes.get(`${g.product}|${g.cur}|${g.cohort}`)
    return [
      ...(showCur ? [g.cur] : []),
      g.cohort,
      ...(hasSizes ? [sizeVal ?? ""] : []),
      ...Array.from({ length: span }, (_, n) => {
        if (!g.cells.has(n)) return ""
        const pastKnown =
          ktMonth !== null && cohortIdx !== null && cohortIdx + n >= ktMonth
        if (pastKnown || beforeHistory) return ""
        const v = g.cells.get(n)
        if (v === null || v === undefined) return ""
        return primary.unit === "ratio"
          ? `${(Number(v) * 100).toFixed(1)}%`
          : String(v)
      }),
    ]
  })
  return { header, rows }
}

function CohortLtvGrid({
  query,
  currency,
  products,
  onReady,
}: {
  query: QueryMetricsParams
  currency?: string
  products?: ShownProduct[]
  onReady?: (result: MetricsResult | undefined) => void
}) {
  const { adminQueries } = useAdminServices()
  const { data, isPending, error } = useQuery(adminQueries.widgetMetrics(query))
  React.useEffect(() => {
    onReady?.(data)
  }, [data, onReady])
  if (isPending && !data) {
    return (
      <div className="flex flex-1 flex-col justify-center gap-2">
        <Skeleton className="h-5 w-full" />
        <Skeleton className="h-5 w-5/6" />
        <Skeleton className="h-5 w-2/3" />
      </div>
    )
  }
  if (error || !data) {
    return <Empty label="Unable to load cohort LTV" />
  }
  return (
    <CohortGridBody
      result={data}
      basis={null}
      currency={currency}
      products={products}
    />
  )
}

function CohortSizesLoader({
  query,
  currency,
  onSizes,
}: {
  query: QueryMetricsParams
  currency?: string
  onSizes: (sizes: Map<string, number>) => void
}) {
  const { adminQueries } = useAdminServices()
  const { data } = useQuery({
    ...adminQueries.widgetMetrics(query),
    meta: undefined,
  })
  React.useEffect(() => {
    if (data) onSizes(extractCohortSizes(data, currency))
  }, [data, currency, onSizes])
  return null
}

function CohortGridBody({
  result,
  basis,
  currency,
  products,
  externalSizes,
}: {
  result: MetricsResult
  basis: string | null
  currency?: string
  products?: ShownProduct[]
  externalSizes?: Map<string, number>
}) {
  const units = useUnits()
  const idx = indexColumns(result.columns)
  const primary = idx.measures[0]
  const at = (name: string) => result.columns.findIndex((c) => c.name === name)
  const cohortAt = at("cohort")
  const monthAt = at("months_since_start")
  const basisAt = at("basis")
  if (!primary || cohortAt < 0 || monthAt < 0)
    return <Empty label="Group by cohort and months since start" />
  const product = productDim(idx.dims)
  const inlineSizes = extractCohortSizes(result, currency)
  const sizes = inlineSizes.size > 0 ? inlineSizes : (externalSizes ?? inlineSizes)
  const grids = new Map<
    string,
    { product?: string; currency: string; rows: MetricsResult["rows"] }
  >()
  for (const row of result.rows) {
    if (basis !== null && basisAt >= 0 && row[basisAt] !== basis) continue
    const c = idx.currency >= 0 ? String(row[idx.currency] ?? "") : ""
    if (currency && c && c !== currency) continue
    const p = product ? String(row[product.index] ?? "") : undefined
    const key = JSON.stringify([p ?? null, c])
    const grid = grids.get(key) ?? { product: p, currency: c, rows: [] }
    grid.rows.push(row)
    grids.set(key, grid)
  }
  const currencies = new Set([...grids.values()].map((g) => g.currency))
  const several = new Set([...grids.values()].map((g) => g.product)).size > 1
  const drawn = productOrder([...grids.values()], (g) => g.product, products)
  const ktMonth = knownThroughMonthIndex(result.known_through, result.timezone)
  const gatedTitle = result.known_through
    ? `Data through ${formatKnownThroughDate(result.known_through, result.timezone)}`
    : "Awaiting provider history"
  const isLtv = primary.name === "cohort_ltv"
  const historyFrom = isLtv ? historyKnownFromDate(result) : null
  const historyTitle = historyFrom
    ? `Payment history starts ${formatKnownThroughDate(historyFrom, result.timezone)}`
    : undefined
  const hasUndated = undatedPSPs(result).length > 0

  if (drawn.length === 0) {
    return (
      <Empty
        label={
          ktMonth !== null || hasUndated
            ? "Awaiting provider history"
            : "no data in range"
        }
      />
    )
  }

  return (
    <div className="flex min-h-0 flex-1 flex-col gap-4 overflow-auto">
      {drawn.map((grid) => {
        const cur = grid.currency || currency
        const label = [
          several && grid.product !== undefined
            ? productName(products, grid.product)
            : "",
          currencies.size > 1 ? grid.currency : "",
        ]
          .filter(Boolean)
          .join(" · ")
        const cohorts = [
          ...new Set(grid.rows.map((r) => String(r[cohortAt]))),
        ].sort()
        const span =
          Math.max(...grid.rows.map((r) => Number(r[monthAt] ?? 0)), 0) + 1
        const cellMap = new Map(
          grid.rows.map((r) => [
            `${r[cohortAt]}:${r[monthAt]}`,
            r[primary.index],
          ])
        )
        const maxMoney =
          primary.unit === "money"
            ? Math.max(
                ...grid.rows.map((r) => {
                  const cohort = String(r[cohortAt])
                  if (
                    isLtv &&
                    isCohortBeforeHistory(cohort, historyFrom, result.timezone)
                  )
                    return 0
                  const n = Number(r[primary.index] ?? 0)
                  return Number.isFinite(n) && n > 0 ? n : 0
                }),
                0
              )
            : 0
        const columns = Array.from({ length: span }, (_, n) => ({
          key: String(n),
          label: n === 0 ? "Month 0" : `+${n}`,
        }))
        const gridHasSize = cohorts.some((cohort) =>
          sizes.has(`${grid.product ?? ""}|${grid.currency}|${cohort}`)
        )
        let knownCount = 0
        let gatedCount = 0
        const rows: HeatRowData[] = cohorts.map((cohort) => {
          const cohortIdx = parseCohortMonthIndex(cohort)
          const beforeHistory =
            isLtv && isCohortBeforeHistory(cohort, historyFrom, result.timezone)
          const cohortSize = sizes.get(
            `${grid.product ?? ""}|${grid.currency}|${cohort}`
          )
          return {
            key: cohort,
            header: formatBucket(`${cohort}-01T12:00:00Z`, "month"),
            size:
              cohortSize !== undefined ? cohortSize.toLocaleString() : undefined,
            cells: Array.from({ length: span }, (_, n) => {
              const key = `${cohort}:${n}`
              if (!cellMap.has(key)) return { key: String(n), text: null }
              const v = cellMap.get(key)
              const pastKnown =
                ktMonth !== null &&
                cohortIdx !== null &&
                cohortIdx + n >= ktMonth
              if (pastKnown) {
                gatedCount++
                return {
                  key: String(n),
                  text: "—",
                  title: gatedTitle,
                  gated: true,
                }
              }
              if (beforeHistory) {
                gatedCount++
                return {
                  key: String(n),
                  text: "—",
                  title: historyTitle,
                  gated: true,
                }
              }
              if (v === undefined || v === null)
                return { key: String(n), text: null }
              knownCount++
              const formatted = formatMeasure(v, primary.unit, cur, units)
              const compactMoney =
                primary.unit === "money" && formatted.endsWith(".00")
                  ? formatted.slice(0, -3)
                  : formatted
              const share =
                primary.unit === "money"
                  ? maxMoney > 0
                    ? Math.max(0, Number(v)) / maxMoney
                    : 0
                  : Number(v)
              return {
                key: String(n),
                text:
                  primary.unit === "ratio"
                    ? `${Math.round(Number(v) * 100)}%`
                    : compactMoney,
                title: formatted,
                share,
              }
            }),
          }
        })
        return (
          <section
            key={JSON.stringify([grid.product ?? null, grid.currency])}
            className="min-w-0"
            data-product={grid.product}
          >
            {label ? (
              <div className="mb-1 text-xs font-medium text-muted-foreground">
                {label}
              </div>
            ) : null}
            {knownCount === 0 ? (
              <Empty
                label={
                  gatedCount > 0 && historyTitle && isLtv
                    ? historyTitle
                    : gatedCount > 0 || hasUndated || ktMonth !== null
                      ? "Awaiting provider history"
                      : "no data in range"
                }
              />
            ) : (
              <HeatGrid
                corner="Cohort"
                sizeHeader={gridHasSize ? "n" : undefined}
                columns={columns}
                rows={rows}
                stickyHeader
                colClassName={primary.unit === "money" ? "min-w-14" : "min-w-10"}
              />
            )}
          </section>
        )
      })}
    </div>
  )
}

export function CohortViz({
  result,
  query,
  currency,
  products,
  sizes,
}: {
  result: MetricsResult
  query?: QueryMetricsParams
  currency?: string
  products?: ShownProduct[]
  sizes?: { result?: MetricsResult }
}) {
  const [basis, setBasis] = React.useState("subscribers")
  const [loadedSizes, setLoadedSizes] = React.useState<
    Map<string, number> | undefined
  >(undefined)
  const [ltvResult, setLtvResult] = React.useState<MetricsResult | undefined>(
    undefined
  )
  const idx = indexColumns(result.columns)
  const primary = idx.measures[0]
  const at = (name: string) => result.columns.findIndex((c) => c.name === name)
  const cohortAt = at("cohort")
  const monthAt = at("months_since_start")
  const basisAt = at("basis")
  const hasInlineSizes = idx.measures.some((m) => m.name === "cohort_members")
  const ltvQuery = React.useMemo(() => cohortLtvQuery(query), [query])
  const hasSizesProp = sizes !== undefined
  const sizesResult = sizes?.result
  const sizesQuery = React.useMemo(
    () => (hasInlineSizes || hasSizesProp ? null : cohortSizesQuery(query)),
    [hasInlineSizes, hasSizesProp, query]
  )
  const providedSizes = React.useMemo(
    () => (sizesResult ? extractCohortSizes(sizesResult, currency) : undefined),
    [sizesResult, currency]
  )
  const externalSizes = hasSizesProp ? providedSizes : loadedSizes
  if (!primary || cohortAt < 0 || monthAt < 0)
    return <Empty label="Group by cohort and months since start" />

  const activeResult = basis === "ltv" && ltvResult ? ltvResult : result
  const activeBasis = basis === "ltv" ? null : basisAt >= 0 ? basis : null
  const canDownload = activeResult.rows.length > 0

  return (
    <div
      className="flex h-full flex-col gap-1.5"
      data-unknown-from={result.known_through ?? undefined}
    >
      {sizesQuery ? (
        <CohortSizesLoader
          query={sizesQuery}
          currency={currency}
          onSizes={setLoadedSizes}
        />
      ) : null}
      <div className="flex flex-wrap items-center justify-between gap-2">
        {basisAt >= 0 ? (
          <Tabs value={basis} onValueChange={(v) => setBasis(String(v))}>
            <TabsList className="h-7">
              <TabsTrigger value="subscribers" className="px-2 text-xs">
                Customers
              </TabsTrigger>
              <TabsTrigger value="mrr" className="px-2 text-xs">
                MRR
              </TabsTrigger>
              {ltvQuery ? (
                <TabsTrigger value="ltv" className="px-2 text-xs">
                  LTV
                </TabsTrigger>
              ) : null}
            </TabsList>
          </Tabs>
        ) : (
          <span />
        )}
        <Button
          type="button"
          size="sm"
          variant="ghost"
          className="h-7 px-2 text-xs text-muted-foreground hover:text-foreground"
          disabled={!canDownload}
          data-cohort-download
          onClick={() => {
            const csv = cohortCsv(
              activeResult,
              activeBasis,
              currency,
              // The LTV read carries its own sizes, read beside it.
              basis === "ltv" && ltvResult ? undefined : externalSizes
            )
            if (!csv.header.length) return
            const suffix =
              basis === "ltv"
                ? "ltv"
                : activeBasis
                  ? `retention-${activeBasis}`
                  : primary.name
            downloadCsv(`cohort-${suffix}.csv`, csv.header, csv.rows)
          }}
        >
          <HugeiconsIcon icon={Download01Icon} className="size-3.5" />
          Download CSV
        </Button>
      </div>
      {basis === "ltv" && ltvQuery ? (
        <CohortLtvGrid
          query={ltvQuery}
          currency={currency}
          products={products}
          onReady={setLtvResult}
        />
      ) : (
        <CohortGridBody
          result={result}
          basis={basisAt >= 0 ? basis : null}
          currency={currency}
          products={products}
          externalSizes={externalSizes}
        />
      )}
    </div>
  )
}

export function MatrixViz({
  result,
  currency,
}: {
  result: MetricsResult
  currency?: string
}) {
  const units = useUnits()
  const idx = indexColumns(result.columns)
  const [rowDim, colDim] = idx.dims.filter((d) => d.name !== "currency")
  const primary = idx.measures[0]
  const hasPlanDim =
    rowDim?.name === "from_plan" ||
    rowDim?.name === "to_plan" ||
    rowDim?.name === "plan" ||
    colDim?.name === "from_plan" ||
    colDim?.name === "to_plan" ||
    colDim?.name === "plan"
  const planLabel = usePlanLabels(hasPlanDim)
  const dimText = (dim: string, val: string) =>
    dim === "from_plan" || dim === "to_plan" || dim === "plan"
      ? planLabel(val)
      : dimValueLabel(dim, val)
  if (!primary || !rowDim || !colDim)
    return <Empty label="Group by two dimensions" />
  if (result.rows.length === 0) return <Empty label="No data in range" />
  const cellStr = (r: MetricsResult["rows"][number], at: number) =>
    String(r[at] ?? "")
  const rowKeys = [
    ...new Set(result.rows.map((r) => cellStr(r, rowDim.index))),
  ].sort()
  const colKeys = [
    ...new Set(result.rows.map((r) => cellStr(r, colDim.index))),
  ].sort()
  const cellMap = new Map(
    result.rows.map((r) => [
      `${cellStr(r, rowDim.index)}\u0000${cellStr(r, colDim.index)}`,
      r,
    ])
  )
  const top = Math.max(
    ...result.rows.map((r) => Math.abs(Number(r[primary.index] ?? 0))),
    0
  )
  const format = (
    r: MetricsResult["rows"][number],
    m: { index: number; unit?: string }
  ) => formatMeasure(r[m.index], m.unit, rowCurrency(r, idx, currency), units)
  const rows: HeatRowData[] = rowKeys.map((r) => ({
    key: r,
    header: dimText(rowDim.name, r),
    cells: colKeys.map((c) => {
      const row = cellMap.get(`${r}\u0000${c}`)
      const v = row ? row[primary.index] : null
      const cellAttr = `${r} ${c}`
      if (!row || v === null || v === undefined)
        return { key: c, text: null, cellAttr }
      const share =
        primary.unit === "ratio"
          ? Number(v)
          : top > 0
            ? Math.abs(Number(v)) / top
            : 0
      return {
        key: c,
        text: format(row, primary),
        title: idx.measures
          .map((m) => `${measureLabel(m.name)}: ${format(row, m)}`)
          .join("\n"),
        share,
        cellAttr,
      }
    }),
  }))
  return (
    <div className="h-full overflow-auto">
      <HeatGrid
        corner={`${humanizeColumn(rowDim.name)} → ${humanizeColumn(colDim.name)}`}
        columns={colKeys.map((c) => ({
          key: c,
          label: dimText(colDim.name, c),
        }))}
        rows={rows}
        stickyHeader
        colClassName="min-w-14"
      />
    </div>
  )
}
