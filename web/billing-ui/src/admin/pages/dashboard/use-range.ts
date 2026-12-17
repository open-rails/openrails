import * as React from "react"
import { useSearchParams } from "#orba/router"
import type { Compare } from "#orba/lib/api/metrics"

import { productsFromParams, withProducts } from "./products"
import {
  forecastCompareFromParams,
  forecastHorizonFromParams,
  rangeFromParams,
  withForecastCompare,
  withForecastHorizon,
  withRange,
  type DashboardRange,
  type DashboardView,
  type ForecastCompare,
  type ForecastHorizon,
} from "./range"

// useDashboardRange reads the range from the URL and replaces it there.
export function useDashboardRange(): [
  DashboardRange,
  (range: DashboardRange) => void,
] {
  const [params, setParams] = useSearchParams()
  return [
    rangeFromParams(params),
    (range) => setParams(withRange(params, range), { replace: true }),
  ]
}

// useForecastHorizon reads the forecast horizon (?forecast=90d) from the URL
// and replaces it there without affecting the historical date range.
export function useForecastHorizon(): [
  ForecastHorizon,
  (horizon: ForecastHorizon) => void,
] {
  const [params, setParams] = useSearchParams()
  return [
    forecastHorizonFromParams(params),
    (horizon) =>
      setParams(withForecastHorizon(params, horizon), { replace: true }),
  ]
}

// useForecastCompare reads the forecast comparison mode
// (?forecast_compare=year|none) from the URL and replaces it there without
// affecting the historical comparison selector.
export function useForecastCompare(): [
  ForecastCompare,
  (compare: ForecastCompare) => void,
] {
  const [params, setParams] = useSearchParams()
  return [
    forecastCompareFromParams(params),
    (compare) =>
      setParams(withForecastCompare(params, compare), { replace: true }),
  ]
}

// useDashboardProducts reads the products picked from the URL (none: every
// product) and replaces them there.
export function useDashboardProducts(): [string[], (ids: string[]) => void] {
  const [params, setParams] = useSearchParams()
  const products = React.useMemo(() => productsFromParams(params), [params])
  return [
    products,
    (ids) => setParams(withProducts(params, ids), { replace: true }),
  ]
}

export function pspFromParams(params: URLSearchParams): string | undefined {
  const value = params.get("psp")?.trim()
  return value && value !== "all" ? value : undefined
}

// useDashboardPSP reads the toolbar PSP filter (?psp=<id>) from the URL and
// replaces it there without mutating saved widget configs.
export function useDashboardPSP(): [
  string | undefined,
  (psp: string | undefined) => void,
] {
  const [params, setParams] = useSearchParams()
  return [
    pspFromParams(params),
    (psp) => {
      const next = new URLSearchParams(params)
      if (psp && psp !== "all") next.set("psp", psp)
      else next.delete("psp")
      setParams(next, { replace: true })
    },
  ]
}

// useDashboardView is the range, currency (?currency=EUR), comparison
// (?compare=previous_year), products (?product=prod_…), and PSP (?psp=psp_…)
// the page shows, kept in the URL; the same view while the URL holds.
export function useDashboardView(): [
  DashboardView,
  (change: {
    currency?: string
    compare?: Compare
    psp?: string
    products?: string[]
  }) => void,
] {
  const [params, setParams] = useSearchParams()
  const view = React.useMemo<DashboardView>(() => {
    const compare = params.get("compare")
    return {
      range: rangeFromParams(params),
      forecastHorizon: forecastHorizonFromParams(params),
      forecastCompare: forecastCompareFromParams(params),
      currency: params.get("currency") ?? undefined,
      compare: compare === "previous_year" ? compare : undefined,
      products: productsFromParams(params),
      psp: pspFromParams(params),
    }
  }, [params])
  return [
    view,
    ({ products, ...change }) => {
      const next = products
        ? withProducts(params, products)
        : new URLSearchParams(params)
      for (const [key, value] of Object.entries(change))
        if (value) next.set(key, value)
        else next.delete(key)
      setParams(next, { replace: true })
    },
  ]
}
