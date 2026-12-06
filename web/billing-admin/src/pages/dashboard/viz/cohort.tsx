// Heat-grid visualizations: Cohort retention heatmap and 2-dimension Matrix,
// sharing sticky-column heat-grid layout and cell shading.
import { AdminMessage, useAdminUI } from "#orba/ui-context"
import * as React from "react"

import { Tabs, TabsList, TabsTrigger } from "#orba/components/ui/tabs"
import type { MetricsResult } from "#orba/lib/api/metrics"

import {
  dimValueLabel,
  formatBucket,
  formatMeasure,
  indexColumns,
  productDim,
  rowCurrency,
} from "../lib"
import { productName, productOrder, type ShownProduct } from "../products"
import { measureLabel } from "../registry"
import { useUnits } from "../units"
import { Empty, heatCellStyle, humanizeColumn } from "./shared"

interface HeatCellData {
  key: string
  text: string | null
  title?: string
  share?: number
  cellAttr?: string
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
    <table className="w-full border-separate border-spacing-0.5 text-[0.6875rem] tabular-nums">
      <thead className={stickyHeader ? "sticky top-0 z-10 bg-card" : undefined}>
        <tr>
          <th
            className={`sticky left-0 ${stickyHeader ? "z-20" : "z-10"} bg-card pr-2 text-left font-medium whitespace-nowrap text-muted-foreground`}
          >
            {corner}
          </th>
          {columns.map((col) => (
            <th
              key={col.key}
              className={`${colClassName} ${stickyHeader ? "bg-card px-1 whitespace-nowrap" : ""} text-center font-medium text-muted-foreground`}
            >
              {col.label}
            </th>
          ))}
        </tr>
      </thead>
      <tbody>
        {rows.map((row) => (
          <tr key={row.key}>
            <th className="sticky left-0 z-10 bg-card pr-2 text-left font-medium whitespace-nowrap">
              {row.header}
            </th>
            {row.cells.map((cell) =>
              cell.text === null ? (
                <td key={cell.key} data-matrix-cell={cell.cellAttr} />
              ) : (
                <td
                  key={cell.key}
                  data-matrix-cell={cell.cellAttr}
                  title={cell.title}
                  className="rounded-sm px-1 py-1 text-center"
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

export function CohortViz({
  result,
  currency,
  products,
}: {
  result: MetricsResult
  currency?: string
  products?: ShownProduct[]
}) {
  const { text: adminText } = useAdminUI()
  const [basis, setBasis] = React.useState("subscribers")
  const idx = indexColumns(result.columns)
  const primary = idx.measures[0]
  const at = (name: string) => result.columns.findIndex((c) => c.name === name)
  const cohortAt = at("cohort")
  const monthAt = at("months_since_start")
  const basisAt = at("basis")
  if (!primary || cohortAt < 0 || monthAt < 0)
    return <Empty label={adminText("Group by cohort and months since start")} />
  const product = productDim(idx.dims)
  const grids = new Map<
    string,
    { product?: string; currency: string; rows: MetricsResult["rows"] }
  >()
  for (const row of result.rows) {
    if (basisAt >= 0 && row[basisAt] !== basis) continue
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
  return (
    <div className="flex h-full flex-col gap-2">
      {basisAt >= 0 ? (
        <Tabs value={basis} onValueChange={(v) => setBasis(String(v))}>
          <TabsList className="h-7">
            <TabsTrigger value="subscribers" className="px-2 text-xs">
              <AdminMessage id={"Customers"} />
            </TabsTrigger>
            <TabsTrigger value="mrr" className="px-2 text-xs">
              MRR
            </TabsTrigger>
          </TabsList>
        </Tabs>
      ) : null}
      {drawn.length === 0 ? (
        <Empty label={adminText("no data in range")} />
      ) : (
        <div className="flex min-h-0 flex-1 flex-col gap-4 overflow-auto">
          {drawn.map((grid) => {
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
            const columns = Array.from({ length: span }, (_, n) => ({
              key: String(n),
              label: n === 0 ? adminText("Month 0") : `+${n}`,
            }))
            const rows: HeatRowData[] = cohorts.map((cohort) => ({
              key: cohort,
              header: formatBucket(`${cohort}-01T12:00:00Z`, "month"),
              cells: Array.from({ length: span }, (_, n) => {
                const v = cellMap.get(`${cohort}:${n}`)
                if (v === undefined || v === null)
                  return { key: String(n), text: null }
                return {
                  key: String(n),
                  text:
                    primary.unit === "ratio"
                      ? `${Math.round(Number(v) * 100)}%`
                      : formatMeasure(v, primary.unit),
                  title: formatMeasure(v, primary.unit),
                  share: Number(v),
                }
              }),
            }))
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
                <div className="overflow-x-auto">
                  <HeatGrid
                    corner={<AdminMessage id={"Cohort"} />}
                    columns={columns}
                    rows={rows}
                  />
                </div>
              </section>
            )
          })}
        </div>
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
  const { text: adminText } = useAdminUI()
  const units = useUnits()
  const idx = indexColumns(result.columns)
  const [rowDim, colDim] = idx.dims.filter((d) => d.name !== "currency")
  const primary = idx.measures[0]
  if (!primary || !rowDim || !colDim)
    return <Empty label={adminText("Group by two dimensions")} />
  if (result.rows.length === 0)
    return <Empty label={adminText("No data in range")} />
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
    header: dimValueLabel(rowDim.name, r),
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
          label: dimValueLabel(colDim.name, c),
        }))}
        rows={rows}
        stickyHeader
        colClassName="min-w-14"
      />
    </div>
  )
}
