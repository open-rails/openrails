import * as React from "react"
import { useSearchParams } from "#orck/admin/router"
import type { Compare } from "#orck/admin/lib/api/metrics"

import { productsFromParams, withProducts } from "./products"
import {
  rangeFromParams,
  withRange,
  type DashboardRange,
  type DashboardView,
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

// useDashboardView is the range, currency (?currency=EUR), comparison
// (?compare=previous_year) and products (?product=prod_…) the page shows,
// kept in the URL; the same view while the URL holds.
export function useDashboardView(): [
  DashboardView,
  (change: { currency?: string; compare?: Compare }) => void,
] {
  const [params, setParams] = useSearchParams()
  const view = React.useMemo<DashboardView>(() => {
    const compare = params.get("compare")
    return {
      range: rangeFromParams(params),
      currency: params.get("currency") ?? undefined,
      compare: compare === "previous_year" ? compare : undefined,
      products: productsFromParams(params),
    }
  }, [params])
  return [
    view,
    (change) => {
      const next = new URLSearchParams(params)
      for (const [key, value] of Object.entries(change))
        if (value) next.set(key, value)
        else next.delete(key)
      setParams(next, { replace: true })
    },
  ]
}

// useWidgetPSP is the PSP one widget is narrowed to (?psp.<widget>=psp_…),
// kept in the URL beside the page's view: a drill-down, never the saved
// layout.
export function useWidgetPSP(
  widget: string
): [string | undefined, (psp: string | undefined) => void] {
  const [params, setParams] = useSearchParams()
  const key = `psp.${widget}`
  return [
    params.get(key) ?? undefined,
    (psp) => {
      const next = new URLSearchParams(params)
      if (psp) next.set(key, psp)
      else next.delete(key)
      setParams(next, { replace: true })
    },
  ]
}
