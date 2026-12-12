// Shared visualization primitives: PSP/dimension labels, memoized chart data,
// tooltips, axis formatting, color/group helpers, and reusable tile/heat cells.
import * as React from "react"
import type { ComponentProps, CSSProperties } from "react"
import { useQuery } from "@tanstack/react-query"
import type { ListPage, PSP, Product } from "#orck/wire"

import {
  ChartTooltipContent,
  type ChartConfig,
} from "#orba/components/ui/chart"
import type { MetricsResult } from "#orba/lib/api/metrics"
import { useAdminServices } from "#orba/context"
import { useAccess, useMerchantConfig } from "#orba/lib/capabilities"
import { formatSummaryAmount } from "#orba/lib/format"
import { cn } from "#orba/lib/utils"

import {
  inProgressLabel,
  isTailKey,
  stripTailKey,
} from "../incomplete"
import {
  chartColor,
  dimValueLabel,
  exactKey,
  formatMeasure,
  formatPlanLabel,
  groupSeries,
  indexColumns,
  isProductDim,
  partialExcludedPSPs,
  productDim,
  undatedPSPs,
  type DimLabel,
  type Drawn,
  type PivotSeries,
  type SeriesGroup,
} from "../lib"
import { productName, productOrder, type ShownProduct } from "../products"
import { measureLabel, type Registry } from "../registry"
import { useUnits } from "../units"

// humanizeColumn turns a result column name (first_failure_reason) into a
// display label (First failure reason).
export const humanizeColumn = measureLabel

const keysByID = (page: ListPage<PSP>): Record<string, string> =>
  Object.fromEntries(page.data.map((p) => [p.id, p.key]))

// usePSPKeys names a PSP by its key for callers allowed to read PSPs; an
// unread PSP keeps its id.
export function usePSPKeys(enabled: boolean): (id: string) => string {
  const { adminQueries } = useAdminServices()
  const config = useMerchantConfig()
  const keys = useQuery({
    ...adminQueries.psps(),
    meta: undefined,
    enabled: config && enabled,
    select: keysByID,
  }).data
  return React.useCallback((id: string) => keys?.[id] ?? id, [keys])
}

const PLAN_DIMS = new Set(["plan", "from_plan", "to_plan"])

function cadenceLabel(
  months: number | null | undefined,
  hours: number | null | undefined
): string {
  if (months === 1) return "Monthly"
  if (months === 3) return "Quarterly"
  if (months === 6) return "Semiannual"
  if (months === 12) return "Annual"
  if (months && months > 1) return `Every ${months} mo`
  if (hours === 24) return "Daily"
  if (hours === 168) return "Weekly"
  if (hours && hours > 0) return `Every ${hours} hr`
  return ""
}

function compactMoney(amount: string, currency: string): string {
  const formatted = formatSummaryAmount(amount, currency)
  return formatted.endsWith(".00") ? formatted.slice(0, -3) : formatted
}

function planLabelsByKey(page: { data: Product[] }): Record<string, string> {
  const out: Record<string, string> = {}
  for (const product of page.data) {
    const prodName = product.display_name || formatPlanLabel(product.key)
    const seen = new Map<string, number>()
    const candidates: { fullKey: string; base: string; priceKey: string }[] = []
    for (const price of product.prices ?? []) {
      const fullKey = `${product.key}:${price.key}`
      const cadence = cadenceLabel(
        price.fixed?.billing_interval_months,
        price.fixed?.billing_interval_hours
      )
      const amt =
        price.fixed?.unit_amount && price.currency
          ? compactMoney(price.fixed.unit_amount, price.currency)
          : ""
      const detail = [cadence, amt].filter(Boolean).join(" ")
      const base = detail ? `${prodName} · ${detail}` : formatPlanLabel(fullKey)
      seen.set(base, (seen.get(base) ?? 0) + 1)
      candidates.push({ fullKey, base, priceKey: price.key })
    }
    for (const c of candidates) {
      out[c.fullKey] =
        (seen.get(c.base) ?? 0) > 1 ? formatPlanLabel(c.fullKey) : c.base
    }
  }
  return out
}

// usePlanLabels resolves a plan dimension value ("product:price") to a friendly
// catalog price label when catalog read access is available, falling back to a
// humanized slug.
export function usePlanLabels(enabled: boolean): (raw: string) => string {
  const { adminQueries } = useAdminServices()
  const access = useAccess()
  const canReadCatalog =
    access?.catalog === "read" || access?.catalog === "update"
  const labels = useQuery({
    ...adminQueries.allProducts(),
    meta: undefined,
    enabled: canReadCatalog && enabled,
    select: planLabelsByKey,
  }).data
  return React.useCallback(
    (raw: string) => labels?.[raw] ?? formatPlanLabel(raw),
    [labels]
  )
}

// useDimLabel resolves a dimension cell: product by name, PSP by key when
// provided, plan via catalog/humanized label, or the standard human-readable label.
export function useDimLabel(
  products?: ShownProduct[],
  pspKey?: (id: string) => string,
  planLabel?: (raw: string) => string
): DimLabel {
  return React.useCallback(
    (dim, value) =>
      isProductDim(dim)
        ? productName(products, value)
        : dim === "psp" && pspKey && value
          ? pspKey(String(value))
          : PLAN_DIMS.has(dim) && value
            ? (planLabel ? planLabel(String(value)) : formatPlanLabel(String(value)))
            : dimValueLabel(dim, value),
    [products, pspKey, planLabel]
  )
}

export type ProductSplit = "apart" | "coloured" | null

// perProductSplit decides how a per-product result draws: separate charts when
// another dimension also splits it, else one chart coloured by product.
export function perProductSplit(
  columns: MetricsResult["columns"],
  registry: Registry
): ProductSplit {
  const idx = indexColumns(columns)
  if (!productDim(idx.dims)) return null
  if (!registry.perProduct(idx.measures.map((m) => m.name))) return null
  return idx.dims.some((d) => !isProductDim(d.name) && d.name !== "currency")
    ? "apart"
    : "coloured"
}

export const unnamed =
  (label: DimLabel): DimLabel =>
  (dim, value) =>
    isProductDim(dim) ? "" : label(dim, value)

export function productSeries<T extends PivotSeries>(
  series: T[],
  split: ProductSplit,
  products?: ShownProduct[]
): T[] {
  if (!split) return series
  return series.map((s) => ({
    ...s,
    stack: `${s.measure}:${s.product ?? ""}`,
    color:
      split === "coloured"
        ? (products?.find((p) => p.id === s.product)?.color ?? s.color)
        : s.color,
  }))
}

// orderSeriesGroups groups series by unit/currency (and product when drawn
// apart), preserving the page's product order.
export function orderSeriesGroups<T extends PivotSeries>(
  series: T[],
  apart: boolean,
  products?: ShownProduct[]
): SeriesGroup<T>[] {
  return apart
    ? productOrder(
        groupSeries(series, (id) => productName(products, id)),
        (g) => g.product,
        products
      )
    : groupSeries(series)
}

// useDrawn returns a referentially stable chart payload when refetches return
// identical figures, preventing redundant chart redraws.
export function useDrawn(result: MetricsResult, psp?: string): Drawn
export function useDrawn(
  result?: MetricsResult,
  psp?: string
): Drawn | undefined
export function useDrawn(
  result?: MetricsResult,
  psp?: string
): Drawn | undefined {
  const columns = result?.columns
  const rows = result?.rows
  const grain = result?.grain
  const timezone = result?.timezone
  const range = result?.range
  const knownThrough = result?.known_through
  const undated = result
    ? undatedPSPs(result, psp).length > 0 &&
      partialExcludedPSPs(result, psp).length === 0
    : false
  return React.useMemo(
    () =>
      columns && rows && range
        ? {
            columns,
            rows,
            grain,
            timezone,
            range,
            known_through: knownThrough,
            undated,
          }
        : undefined,
    [columns, rows, grain, timezone, range, knownThrough, undated]
  )
}

export function Empty({ label }: { label: string }) {
  return (
    <div className="flex h-full min-h-16 items-center justify-center text-sm text-muted-foreground">
      {label}
    </div>
  )
}

export function seriesColor(s: { color?: string }, i: number): string {
  return s.color ?? chartColor(i)
}

export function seriesLabel(series?: PivotSeries): string | undefined {
  if (!series) return undefined
  return series.label === series.measure
    ? humanizeColumn(series.label)
    : series.label
}

export function buildChartConfig(
  items: { key: string; label?: string; color?: string }[]
): ChartConfig {
  const config: ChartConfig = {}
  items.forEach((item, i) => {
    config[item.key] = {
      ...(item.label !== undefined ? { label: item.label } : {}),
      color: seriesColor(item, i),
    }
  })
  return config
}

// MetricTooltip formats a hovered value from the exact wire cell under
// exactKey, falling back to the plotted Number.
export function MetricTooltip({
  series,
  swatchFillOpacity,
  incompleteFrom,
  staleBucketFromMs,
  inProgressBucketFromMs,
  grain,
  timeZone,
  payload,
  ...props
}: ComponentProps<typeof ChartTooltipContent> & {
  series: PivotSeries[]
  swatchFillOpacity?: number
  incompleteFrom?: string | null
  staleBucketFromMs?: number | null
  inProgressBucketFromMs?: number | null
  grain?: string
  timeZone?: string
}) {
  const units = useUnits()
  const incompleteMs = incompleteFrom ? Date.parse(incompleteFrom) : NaN
  const thresholdMs =
    typeof staleBucketFromMs === "number" && Number.isFinite(staleBucketFromMs)
      ? staleBucketFromMs
      : incompleteMs
  const inProgressFromMs =
    typeof inProgressBucketFromMs === "number" &&
    Number.isFinite(inProgressBucketFromMs)
      ? inProgressBucketFromMs
      : NaN
  const staleDate = React.useMemo(() => {
    if (!incompleteFrom) return null
    const d = new Date(incompleteFrom)
    if (Number.isNaN(d.getTime())) return null
    return d.toLocaleDateString(undefined, {
      month: "short",
      day: "numeric",
      ...(timeZone ? { timeZone } : {}),
    })
  }, [incompleteFrom, timeZone])
  const normalizedPayload = React.useMemo(() => {
    if (!payload?.length) return payload
    const baseKeys = new Set<string>()
    for (const item of payload) {
      if (item.type === "none") continue
      const key = String(item.dataKey ?? item.name ?? "")
      if (key && !isTailKey(key)) baseKeys.add(key)
    }
    return payload.flatMap((item) => {
      if (item.type === "none") return [item]
      const key = String(item.dataKey ?? item.name ?? "")
      if (!isTailKey(key)) return [item]
      const baseKey = stripTailKey(key)
      if (baseKeys.has(baseKey)) return []
      const foundIndex = series.findIndex((s) => s.key === baseKey)
      const found = foundIndex >= 0 ? series[foundIndex] : undefined
      return [
        {
          ...item,
          name: baseKey,
          dataKey: baseKey,
          color: found ? seriesColor(found, foundIndex) : item.color,
        },
      ]
    })
  }, [payload, series])
  const hasStaleNote = Number.isFinite(thresholdMs) && Boolean(staleDate)
  const hasInProgressNote = Number.isFinite(inProgressFromMs)
  return (
    <ChartTooltipContent
      {...props}
      payload={normalizedPayload}
      labelFormatter={
        hasStaleNote || hasInProgressNote
          ? (value, tipPayload) => {
              const row = tipPayload?.[0]?.payload as
                | { bucketISO?: unknown }
                | undefined
              const iso =
                typeof row?.bucketISO === "string" ? row.bucketISO : ""
              const rowMs = iso ? Date.parse(iso) : NaN
              if (
                hasStaleNote &&
                Number.isFinite(rowMs) &&
                rowMs >= thresholdMs
              ) {
                return (
                  <div className="flex flex-col gap-0.5">
                    <span>{value}</span>
                    <span className="text-[0.6875rem] font-normal text-muted-foreground">
                      {`Stale as of ${staleDate}`}
                    </span>
                  </div>
                )
              }
              if (
                hasInProgressNote &&
                Number.isFinite(rowMs) &&
                rowMs >= inProgressFromMs
              ) {
                return (
                  <div className="flex flex-col gap-0.5">
                    <span>{value}</span>
                    <span
                      className="text-[0.6875rem] font-normal text-muted-foreground"
                      data-tooltip-in-progress="true"
                    >
                      {inProgressLabel(grain)}
                    </span>
                  </div>
                )
              }
              return value
            }
          : props.labelFormatter
      }
      formatter={(value, name, item) => {
        const foundIndex = series.findIndex((s) => s.key === String(name))
        const found = foundIndex >= 0 ? series[foundIndex] : undefined
        const matched = found ?? series[0]
        const swatchColor =
          item.color ?? (found ? seriesColor(found, foundIndex) : undefined)
        const row = (item as { payload?: unknown }).payload
        const exact =
          row && typeof row === "object"
            ? (row as Record<string, unknown>)[exactKey(String(name))]
            : undefined
        const cell =
          typeof exact === "string" || typeof exact === "number"
            ? exact
            : Number(value)
        return (
          <div className="flex w-full items-center justify-between gap-3">
            <span className="flex items-center gap-1.5 text-muted-foreground">
              {swatchColor ? (
                swatchFillOpacity !== undefined ? (
                  <span
                    aria-hidden
                    data-tooltip-swatch="area"
                    className="relative h-2.5 w-2.5 shrink-0 overflow-hidden rounded-[2px] border-[1.5px] border-solid"
                    style={{ borderColor: swatchColor }}
                  >
                    <span
                      className="absolute inset-0"
                      style={{
                        backgroundColor: swatchColor,
                        opacity: swatchFillOpacity,
                      }}
                    />
                  </span>
                ) : (
                  <span
                    aria-hidden
                    data-tooltip-swatch="solid"
                    className="h-2 w-2 shrink-0 rounded-[2px]"
                    style={{ backgroundColor: swatchColor }}
                  />
                )
              ) : null}
              <span>{seriesLabel(found) ?? name}</span>
            </span>
            <span className="font-mono font-medium tabular-nums">
              {formatMeasure(cell, matched?.unit, matched?.currency, units)}
            </span>
          </div>
        )
      }}
    />
  )
}

// formatAxisTick compacts large money values on chart Y-axes ($12K, $1.5M)
// while keeping smaller amounts and tooltips at full precision.
export function formatAxisTick(
  v: number,
  unit: string | undefined,
  currency: string | undefined,
  units: ReturnType<typeof useUnits>
): string {
  if (unit === "money" && currency && Math.abs(v) >= 1_000) {
    const code = currency.trim().toUpperCase()
    if (
      !units[code] &&
      /^[A-Z]{3}$/.test(code) &&
      Intl.supportedValuesOf("currency").includes(code)
    ) {
      return new Intl.NumberFormat(undefined, {
        style: "currency",
        currency: code,
        notation: "compact",
        maximumFractionDigits: 1,
      }).format(v)
    }
    const compact = new Intl.NumberFormat(undefined, {
      notation: "compact",
      maximumFractionDigits: 1,
    }).format(v)
    return `${compact} ${units[code]?.name ?? code}`
  }
  return formatMeasure(v, unit, currency, units)
}

// rateAxisTop rounds a rate axis top to a clean step above peak (capped at 100%
// unless peak itself exceeds 100%).
export function rateAxisTop(max: number): number {
  if (max > 1) return Math.ceil(max * 10.2) / 10
  const raw = max * 1.25
  const step = 10 ** Math.floor(Math.log10(raw))
  return Math.min(1, Number((Math.ceil(raw / step) * step).toPrecision(12)))
}

// Headline renders a primary tile figure with an optional "+N more" suffix.
export function Headline({
  value,
  more = 0,
  tone,
}: {
  value: string
  more?: number
  tone?: string
}) {
  return (
    <div className="flex shrink-0 flex-wrap items-baseline gap-x-2 gap-y-0.5">
      <span
        className={cn(
          "text-2xl leading-tight font-semibold tabular-nums @min-[12rem]/tile:text-3xl",
          tone
        )}
        data-headline
      >
        {value}
      </span>
      {more > 0 ? (
        <span className="text-xs text-muted-foreground">+{more} more</span>
      ) : null}
    </div>
  )
}

// ProductList renders one figure row per product with its colour swatch.
export function ProductList({
  items,
}: {
  items: {
    product: ShownProduct
    value: string
    change?: React.ReactNode
  }[]
}) {
  return (
    <div
      className="flex min-h-0 flex-col gap-0.5 overflow-y-auto"
      data-products
    >
      {items.map(({ product, value, change }) => (
        <div
          key={product.id}
          className="grid grid-cols-[minmax(0,1fr)_auto_auto] items-baseline gap-x-2"
          data-product={product.id}
        >
          <span className="flex min-w-0 items-center gap-1.5 text-xs text-muted-foreground">
            <span
              aria-hidden
              className="size-2 shrink-0 rounded-full"
              style={{ background: product.color }}
            />
            <span className="truncate" title={product.name}>
              {product.name}
            </span>
          </span>
          <span
            className="text-base font-semibold tabular-nums"
            data-product-value
          >
            {value}
          </span>
          <span className="min-w-0">{change}</span>
        </div>
      ))}
    </div>
  )
}

// heatCellStyle shades a heatmap cell (0..1) and switches text color past the
// midpoint for contrast in both themes.
export function heatCellStyle(share: number): CSSProperties {
  const shade = Math.round(Math.max(0, Math.min(1, share)) * 85)
  return {
    background: `color-mix(in oklch, var(--chart-1) ${shade}%, var(--muted))`,
    color: shade > 45 ? "var(--background)" : "var(--foreground)",
  }
}
