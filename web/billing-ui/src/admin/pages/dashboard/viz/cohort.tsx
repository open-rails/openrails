// Heat-grid visualizations: Cohort retention heatmap and 2-dimension Matrix,
// sharing sticky-column heat-grid layout and cell shading.
import * as React from "react"
import { useQuery } from "@tanstack/react-query"

import { useAdminServices } from "#orba/context"
import { Skeleton } from "#orba/components/ui/skeleton"
import { Tabs, TabsList, TabsTrigger } from "#orba/components/ui/tabs"
import type { MetricsResult, QueryMetricsParams } from "#orba/lib/api/metrics"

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

interface HeatRowData {
  key: string
  header: string
  cells: HeatCellData[]
}

function HeatGrid({
  corner,
  columns,
  rows,
  stickyHeader = false,
  colClassName = "min-w-10",
}: {
  corner: React.ReactNode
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
    measures: ["cohort_ltv"],
    by,
    range: query.range,
    filters,
  }
}

function CohortLtvGrid({
  query,
  currency,
  products,
}: {
  query: QueryMetricsParams
  currency?: string
  products?: ShownProduct[]
}) {
  const { adminQueries } = useAdminServices()
  const { data, isPending, error } = useQuery(adminQueries.widgetMetrics(query))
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

function CohortGridBody({
  result,
  basis,
  currency,
  products,
}: {
  result: MetricsResult
  basis: string | null
  currency?: string
  products?: ShownProduct[]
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
        let knownCount = 0
        let gatedCount = 0
        const rows: HeatRowData[] = cohorts.map((cohort) => {
          const cohortIdx = parseCohortMonthIndex(cohort)
          return {
            key: cohort,
            header: formatBucket(`${cohort}-01T12:00:00Z`, "month"),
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
                  gatedCount > 0 || hasUndated || ktMonth !== null
                    ? "Awaiting provider history"
                    : "no data in range"
                }
              />
            ) : (
              <HeatGrid
                corner="Cohort"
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
}: {
  result: MetricsResult
  query?: QueryMetricsParams
  currency?: string
  products?: ShownProduct[]
}) {
  const [basis, setBasis] = React.useState("subscribers")
  const idx = indexColumns(result.columns)
  const primary = idx.measures[0]
  const at = (name: string) => result.columns.findIndex((c) => c.name === name)
  const cohortAt = at("cohort")
  const monthAt = at("months_since_start")
  const basisAt = at("basis")
  const ltvQuery = React.useMemo(() => cohortLtvQuery(query), [query])
  if (!primary || cohortAt < 0 || monthAt < 0)
    return <Empty label="Group by cohort and months since start" />
  return (
    <div
      className="flex h-full flex-col gap-1.5"
      data-unknown-from={result.known_through ?? undefined}
    >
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
      ) : null}
      {basis === "ltv" && ltvQuery ? (
        <CohortLtvGrid
          query={ltvQuery}
          currency={currency}
          products={products}
        />
      ) : (
        <CohortGridBody
          result={result}
          basis={basisAt >= 0 ? basis : null}
          currency={currency}
          products={products}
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
