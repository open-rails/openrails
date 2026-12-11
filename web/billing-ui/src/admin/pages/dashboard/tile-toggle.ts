// Per-tile segmented unit toggle ($ | Users or $ | #) for Overview KPI and
// Forecast tiles. Each tile keeps one hero figure and one delta and toggles
// independently without affecting sibling tiles.
import type { Widget } from "#orba/lib/api/metrics"

import type { Registry } from "./registry"

export type TileUnitMode = "money" | "count"

export interface TileToggleSpec {
  moneyLabel: string
  countLabel: string
  countMeasure: string
  countTitle: string
}

const TOGGLE_BY_MEASURE: Record<string, TileToggleSpec> = {
  mrr: {
    moneyLabel: "$",
    countLabel: "Users",
    countMeasure: "subscribers",
    countTitle: "Paying subscribers",
  },
  cash: {
    moneyLabel: "$",
    countLabel: "#",
    countMeasure: "payments",
    countTitle: "Settled payments",
  },
  mrr_at_risk: {
    moneyLabel: "$",
    countLabel: "Users",
    countMeasure: "subscribers_at_risk",
    countTitle: "At-risk subscribers",
  },
  expected_renewal_revenue: {
    moneyLabel: "$",
    countLabel: "#",
    countMeasure: "expected_renewals",
    countTitle: "Expected renewals",
  },
  expected_new_sales: {
    moneyLabel: "$",
    countLabel: "#",
    countMeasure: "expected_new_sales_count",
    countTitle: "Expected new sales",
  },
}

// tileToggleSpec returns the per-tile unit toggle config when widget is a
// single-figure KPI or forecast tile whose primary measure has an available
// companion count/user measure in the registry.
export function tileToggleSpec(
  widget: Widget,
  registry: Registry
): TileToggleSpec | null {
  if (widget.viz !== "kpi" && widget.viz !== "forecast") return null
  if (widget.query.by && widget.query.by.length > 0) return null
  const primary = widget.query.measures[0]
  if (!primary) return null
  const spec = TOGGLE_BY_MEASURE[primary]
  if (!spec) return null
  if (registry.loaded && !registry.measure(spec.countMeasure)) return null
  return spec
}

// applyTileToggle derives the effective Widget for the selected unit mode.
// In "money" mode (the default) it returns widget unchanged.
export function applyTileToggle(widget: Widget, mode: TileUnitMode): Widget {
  if (mode === "money") return widget
  const primary = widget.query.measures[0]
  const spec = primary ? TOGGLE_BY_MEASURE[primary] : undefined
  if (!spec) return widget

  const filters = widget.query.filters ? { ...widget.query.filters } : undefined

  switch (primary) {
    case "mrr":
      return {
        ...widget,
        title: spec.countTitle,
        query: {
          ...widget.query,
          measures: ["subscribers"],
        },
        chart: undefined,
      }
    case "cash": {
      const nextFilters: Record<string, string[]> = { ...(filters ?? {}) }
      delete nextFilters.cash_kind
      if (!nextFilters.payment_kind) {
        nextFilters.payment_kind = ["sale"]
      }
      return {
        ...widget,
        title: spec.countTitle,
        query: {
          ...widget.query,
          measures: ["payments"],
          filters: nextFilters,
        },
        chart: undefined,
      }
    }
    case "mrr_at_risk":
      return {
        ...widget,
        title: spec.countTitle,
        query: {
          ...widget.query,
          measures: ["subscribers_at_risk"],
        },
        chart: widget.chart
          ? {
              ...widget.chart,
              measures: ["subscribers_at_risk"],
              label: "At-risk subscribers by reason",
            }
          : undefined,
      }
    case "expected_renewal_revenue":
      return {
        ...widget,
        title: spec.countTitle,
        query: {
          ...widget.query,
          measures: [
            "expected_renewals",
            "expected_cancel_rate",
            "expected_rebill_rate",
            "expected_involuntary_rate",
          ],
        },
      }
    case "expected_new_sales":
      return {
        ...widget,
        title: spec.countTitle,
        query: {
          ...widget.query,
          measures: ["expected_new_sales_count", "expected_new_sales_trend"],
        },
      }
    default:
      return widget
  }
}

const STORAGE_PREFIX = "openrails.dashboard.tile-unit."

export function readTileUnitMode(widgetId: string): TileUnitMode {
  if (typeof window === "undefined") return "money"
  try {
    const raw = window.localStorage.getItem(STORAGE_PREFIX + widgetId)
    return raw === "count" ? "count" : "money"
  } catch {
    return "money"
  }
}

export function writeTileUnitMode(widgetId: string, mode: TileUnitMode): void {
  if (typeof window === "undefined") return
  try {
    if (mode === "money") {
      window.localStorage.removeItem(STORAGE_PREFIX + widgetId)
    } else {
      window.localStorage.setItem(STORAGE_PREFIX + widgetId, mode)
    }
  } catch {
    // Ignore storage quota or private-mode errors.
  }
}
