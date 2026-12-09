// Concise 1-sentence tile tooltips: definition, window, supporting figures,
// and essential freshness/product/caveat notes.
import {
  absDecimal,
  isAmount,
  isNegativeDecimal,
  isPositiveDecimal,
} from "#orba/lib/format"
import type {
  MetricsCell,
  MetricsResult,
  QueryMetricsParams,
  Widget,
} from "#orba/lib/api/metrics"

import {
  GROUP_DIM,
  PRODUCT_DIM,
  collectedRevenue,
  dimValue,
  dimValueLabel,
  formatMeasure,
  indexColumns,
  isProductDim,
  productDim,
  rowCurrency,
} from "./lib"
import {
  pickedEntries,
  productName,
  takesProduct,
  type ProductView,
  type ShownProduct,
} from "./products"
import { termOf } from "./names"
import { calendarDate } from "./range"
import { measureLabel, type Registry } from "./registry"

export interface TileInfo {
  what: string
  window?: string
  figures: { key: string; label: string; value: string; tip?: string }[]
  notes: string[]
}

const MEASURE_INFO: Record<string, string> = {
  expected_renewal_revenue:
    "Expected renewal revenue after scheduled changes and projected churn.",
  expected_new_sales:
    "Projected new sales cash based on recent daily rate and linear trend.",
  expected_new_sales_daily_rate:
    "Current daily new sales run rate fitted over the lookback window.",
  expected_new_sales_trend:
    "30-day linear trend in daily new sales over the lookback window.",
  mrr: "Monthly recurring revenue from active subscriptions.",
  cmrr: "Committed MRR after scheduled cancellations and downgrades.",
  renewals_due: "Total renewal charges due in the window at current prices.",
  scheduled_renewal_loss:
    "Renewal revenue lost to scheduled cancels and downgrades.",
  expected_renewal_loss:
    "Projected renewal revenue lost to churn and failed payments.",
  scheduled_mrr:
    "Scheduled MRR changes from pending cancellations, downgrades, and upgrades.",
  scheduled_revenue:
    "Paid deferred revenue scheduled to be recognised over the window.",
  mrr_at_risk: "MRR in dunning, delinquent accounts, or with expiring cards.",
  unconfirmed_mrr:
    "MRR from subscriptions not yet confirmed by their provider.",
  mrr_movements:
    "Net MRR change across new, expansion, reactivation, contraction, and churn.",
  net_expansion_mrr:
    "Net MRR change from upgrades, downgrades, and seat or price changes.",
  entry_arpa: "Average starting MRR per new customer, excluding reactivations.",
  entries: "New customers by starting plan, excluding reactivations.",
  plan_move_rate:
    "Share of starting subscriptions on each plan that switched plans.",
  plan_moves: "Existing subscriptions that switched plans in the window.",
  nrr: "Share of starting recurring revenue retained from existing customers.",
  cohort_retention:
    "Groups customers by the month they first started paying and shows what percentage remain active 1, 2, 3+ months later. Customers measures the share of original subscribers still paying; MRR measures the share of their original monthly recurring revenue still retained (which can exceed 100% when customers upgrade to higher tiers).",
  recognized_revenue: "Revenue earned during the window.",
  cash: "Net cash collected after refunds and chargebacks.",
  members:
    "Unique customers with active access from a subscription, grant, comp, or purchase.",
  subscriber_churn_rate:
    "Share of starting subscribers who stopped paying in the window.",
  first_try_rebill_approval_rate:
    "Share of attempted renewals approved on the first try.",
  rebill_rate: "Share of due and closed renewals that were paid.",
  authorization_rate: "Share of issuer-answered charges that were approved.",
  issuer_discretion_decline_rate:
    "Share of issuer-answered charges declined by the bank.",
  processing_error_rate:
    "Share of payment attempts that failed from PSP, network, or processing errors.",
  merchant_refusal_rate:
    "Share of payment attempts refused by merchant or gateway rules before reaching the issuer.",
  vamp_ratio: "Visa's fraud and dispute monitoring ratio.",
  refund_rate: "Refunds as a share of sales.",
  checkout_conversion_rate: "Share of started checkouts that were paid.",
}

const MOVEMENT_INFO: Record<string, string> = {
  new: "Customers who started their first subscription in the window.",
  reactivation: "Returning customers who started a subscription after a gap.",
}

const CHURN_INFO: Record<string, string> = {
  voluntary:
    "Share of starting subscribers who canceled voluntarily or by merchant action.",
  involuntary: "Share of starting subscribers lost to failed payments.",
}

const UNSPLIT_CHARGE = new Set([
  "attempts",
  "authorization_rate",
  "issuer_discretion_decline_rate",
  "processing_error_rate",
  "merchant_refusal_rate",
])
const UNSPLIT_USAGE = new Set([
  "usage_charged",
  "usage_units",
  "active_customers",
  "customers_at_depletion_risk",
])

function unsplitReason(measures: string[], registry: Registry): string {
  if (measures.some((m) => UNSPLIT_CHARGE.has(m)))
    return "one charge may cover several products."
  if (measures.some((m) => Boolean(registry.measure(m)?.program)))
    return "card network monitors count the whole merchant."
  if (measures.some((m) => UNSPLIT_USAGE.has(m)))
    return "usage is metered per customer, not per product."
  return "it covers every product."
}

function dates(result: MetricsResult) {
  const timeZone = result.timezone ?? "UTC"
  const day = (iso: string, withYear = false) =>
    new Date(iso).toLocaleDateString(undefined, {
      month: "short",
      day: "numeric",
      ...(withYear ? { year: "numeric" } : {}),
      timeZone,
    })
  const last = (iso: string) => new Date(Date.parse(iso) - 1).toISOString()
  const yearOf = (iso: string) => calendarDate(iso, timeZone).slice(0, 4)
  return {
    span: (r: { from: string; to: string }) => {
      const end = last(r.to)
      const sameYear =
        yearOf(r.from) === yearOf(result.range.from) &&
        yearOf(end) === yearOf(last(result.range.to))
      return `${day(r.from, !sameYear)} – ${day(end, !sameYear)}`
    },
    at: (iso: string) => day(last(iso)),
  }
}

export function tileInfo(
  widget: Widget,
  result: MetricsResult | undefined,
  registry: Registry,
  text: (s: string) => string,
  {
    currency,
    collected,
    psp,
    products,
  }: {
    currency?: string
    collected?: MetricsResult
    psp?: string
    products?: ShownProduct[]
  } = {}
): TileInfo {
  const measures = widget.query.measures
  const first = measures[0] ?? ""
  const {
    churn_type: churn,
    movement,
    member_state: state,
  } = widget.query.filters ?? {}
  const described =
    first === "subscriber_churn_rate" && churn?.length === 1
      ? CHURN_INFO[churn[0]]
      : first === "subscriber_movements" && movement?.length === 1
        ? MOVEMENT_INFO[movement[0]]
        : first === "members" && state?.length === 1
          ? dimValue("member_state", state[0])?.tip
          : MEASURE_INFO[first]
  const meta = registry.measure(first)
  const what = described
    ? text(described)
    : (meta?.description.split(/[;:]/)[0] ?? measureLabel(first))
  const info: TileInfo = { what, figures: [], notes: [] }
  if (!result) return info

  const d = dates(result)
  const snapshot = measures.every(
    (m) => registry.measure(m)?.class === "snapshot"
  )
  const series = result.columns.some((c) => c.kind === "time")
  const unit = meta?.unit

  if (widget.viz === "forecast") {
    const days = Math.round(
      (Date.parse(result.range.to) - Date.parse(result.range.from)) / 86_400_000
    )
    const isNewSales = first === "expected_new_sales"
    info.window = `${text("Next")} ${days} ${text("days")}: ${text(isNewSales ? "projected new sales" : "renewals due")} ${d.span(result.range)}.`
  } else if (snapshot && !series) {
    info.window = `${text("At")} ${d.at(result.range.to)}.`
  } else if (series) {
    info.window = `${text("Window:")} ${d.span(result.range)}.`
  } else if (meta?.class === "median") {
    info.window = `${text("Median over")} ${d.span(result.range)}.`
  } else if (unit === "ratio") {
    const suffix =
      first === "subscriber_churn_rate" ? `, ${text("monthly")}` : ""
    info.window = `${text("Rate over")} ${d.span(result.range)}${suffix}.`
  } else {
    info.window = `${text("Total over")} ${d.span(result.range)}.`
  }

  const idx = indexColumns(result.columns)
  const row = result.rows[0]
  const cell = (name: string): MetricsCell => {
    const m = idx.measures.find((x) => x.name === name)
    return m && row ? row[m.index] : null
  }
  const has = (name: string) => idx.measures.some((m) => m.name === name)
  const pushFig = (key: string, label: string, value: string, tip?: string) =>
    info.figures.push({ key, label: text(label), value, tip })

  if (widget.viz === "forecast") {
    const isNewSales = first === "expected_new_sales"
    const period = idx.measures
      .map((m) => result.columns[m.index]?.period)
      .find(Boolean)
    const months = period ? d.span(period) : ""
    const money = (v: MetricsCell) =>
      formatMeasure(v, "money", rowCurrency(row ?? [], idx, currency))
    const deduct = (name: string) => {
      const v = cell(name)
      if (v === null) return "—"
      const raw = String(v)
      if (isAmount(raw)) {
        const sign = isPositiveDecimal(raw)
          ? "−"
          : isNegativeDecimal(raw)
            ? "+"
            : ""
        return `${sign}${money(absDecimal(raw) ?? raw)}`
      }
      const n = Number(v)
      return `${n > 0 ? "−" : n < 0 ? "+" : ""}${money(Math.abs(n))}`
    }

    if (isNewSales) {
      if (has("expected_new_sales_daily_rate"))
        pushFig(
          "expected_new_sales_daily_rate",
          "Daily rate",
          money(cell("expected_new_sales_daily_rate")),
          `${text("Current daily pace,")} ${months}`
        )
      if (has("expected_new_sales_trend")) {
        const trend = cell("expected_new_sales_trend")
        const n = trend === null ? NaN : Number(trend)
        const trendText = !Number.isFinite(n)
          ? "—"
          : `${n > 0 ? "+" : n < 0 ? "−" : ""}${formatMeasure(Math.abs(n), "ratio")} ${text("per 30 days")}`
        pushFig(
          "expected_new_sales_trend",
          "Trend",
          trendText,
          `${text("Linear trend,")} ${months}`
        )
      }
      if (has("expected_new_sales"))
        pushFig(
          "expected_new_sales",
          "Expected",
          money(cell("expected_new_sales"))
        )
      if (collected) {
        const brought = collectedRevenue(collected, psp)
        pushFig(
          "collected",
          "Collected over the range",
          brought === null ? "—" : money(brought),
          brought === null && collected.known_through
            ? `${text("Provider data ends")} ${d.at(collected.known_through)}.`
            : brought === null
              ? text("Waiting for provider history.")
              : `${text("New sales paid")} ${d.span(collected.range)}`
        )
      }
      info.notes.push(
        text(
          "Extrapolates daily initial-sale cash and linear trend from the prior three months, clamped at zero per day."
        )
      )
      if (!row || cell(first) === null)
        info.notes.push(
          text("Needs new-sales history in the prior three months.")
        )
      return info
    }

    if (has("renewals_due"))
      pushFig(
        "renewals_due",
        "Due",
        money(cell("renewals_due")),
        text("Dated renewals at current prices.")
      )
    if (has("scheduled_renewal_loss"))
      pushFig(
        "scheduled_renewal_loss",
        "Scheduled cancels and downgrades",
        deduct("scheduled_renewal_loss")
      )
    if (has("expected_renewal_loss"))
      pushFig(
        "expected_renewal_loss",
        "Expected cancels and failed payments",
        deduct("expected_renewal_loss")
      )
    if (has("expected_renewal_revenue"))
      pushFig(
        "expected_renewal_revenue",
        "Expected",
        money(cell("expected_renewal_revenue"))
      )

    const cancels = cell("expected_cancel_rate")
    const paid = cell("expected_rebill_rate")
    if (has("expected_cancel_rate"))
      pushFig(
        "expected_cancel_rate",
        "Cancel rate",
        `${formatMeasure(cancels, "ratio")} ${text("a month")}`,
        `${text("Unscheduled voluntary churn,")} ${months}`
      )
    if (paid !== null)
      pushFig(
        "expected_rebill_rate",
        "Renewals paid",
        formatMeasure(paid, "ratio"),
        `${text("Renewal outcomes,")} ${months}`
      )
    else if (has("expected_involuntary_rate"))
      pushFig(
        "expected_involuntary_rate",
        "Failed payments",
        `${formatMeasure(cell("expected_involuntary_rate"), "ratio")} ${text("a month")}`,
        `${text("Involuntary churn,")} ${months}`
      )
    if (collected) {
      const brought = collectedRevenue(collected, psp)
      pushFig(
        "collected",
        "Collected over the range",
        brought === null ? "—" : money(brought),
        brought === null && collected.known_through
          ? `${text("Provider data ends")} ${d.at(collected.known_through)}.`
          : brought === null
            ? text("Waiting for provider history.")
            : `${text("Renewals paid")} ${d.span(collected.range)}`
      )
    }
    info.notes.push(
      text(
        "Expected = due − scheduled − expected, projected from recent cancel and renewal rates."
      )
    )
    if (!row) info.notes.push(text("Nothing is due in this window."))
    else if (cancels === null)
      info.notes.push(
        `${text("Needs subscriber history from the start of")} ${months}.`
      )
    else if (cell(first) === null)
      info.notes.push(text("Unknown: missing historical rate data."))
    return info
  }

  if (widget.viz === "breakdown") {
    const product = productDim(idx.dims)
    const dim = idx.dims.find((x) => !isProductDim(x.name))
    const measure = idx.measures[0]
    if (dim && measure) {
      const counts = new Map<string, Map<string, number>>()
      for (const r of result.rows) {
        const p = product ? String(r[product.index] ?? "") : ""
        const key = String(r[dim.index] ?? "")
        const own = counts.get(p) ?? new Map<string, number>()
        own.set(key, (own.get(key) ?? 0) + Number(r[measure.index] ?? 0))
        counts.set(p, own)
      }
      const ids = [
        ...(products ?? []).map((p) => p.id).filter((id) => counts.has(id)),
        ...[...counts.keys()].filter(
          (id) => !products?.some((p) => p.id === id)
        ),
      ]
      for (const id of ids) {
        const own = counts.get(id)!
        const order = registry.values([measure.name], dim.name) ?? [
          ...own.keys(),
        ]
        for (const v of order)
          if ((own.get(v) ?? 0) > 0) {
            const name = text(dimValueLabel(dim.name, v))
            info.figures.push({
              key: `${id}:${v}`,
              label:
                product && counts.size > 1
                  ? `${productName(products, id)}: ${name}`
                  : name,
              value: formatMeasure(own.get(v) ?? 0, measure.unit),
              tip: dimValue(dim.name, v)?.tip
                ? text(dimValue(dim.name, v)!.tip)
                : undefined,
            })
          }
      }
    }
    info.notes.push(
      text(
        product
          ? "States sum to each product's total, counting each member once."
          : "States sum to the total, counting each member once."
      )
    )
  }

  if (
    first === "mrr_at_risk" &&
    widget.query.filters?.risk_reason &&
    !widget.query.filters.risk_reason.includes("unverified")
  )
    info.notes.push(text("Excludes subscriptions not yet confirmed by a PSP."))
  if (widget.chart) {
    const label = text(widget.chart.label)
    info.notes.push(
      `${text("Chart:")} ${label.charAt(0).toLowerCase()}${label.slice(1)}.`
    )
  }
  if (first === "subscriber_churn_rate" && churn)
    info.notes.push(
      text("Unattributed and chargeback churn appear below when present.")
    )
  const term = termOf(first)
  if (term) info.notes.push(`${text("Its standard name:")} ${text(term)}.`)

  if (widget.viz === "kpi" || widget.viz === "stat") {
    if (widget.query.compare && !series)
      info.notes.push(
        snapshot
          ? text("Change is net movement over the range, excluding imports.")
          : text("Change compared with the prior window.")
      )
    if (meta?.class === "median" && (!row || cell(first) === null))
      info.notes.push(text("No observations in this window."))
    else if (unit === "ratio" && (!row || cell(first) === null))
      info.notes.push(text("No denominator in this window."))
    else if (!row && unit === "money")
      info.notes.push(text("Nothing recorded in this window."))
  }
  return info
}

export function productNotes(
  saved: QueryMetricsParams,
  result: MetricsResult | undefined,
  view: ProductView,
  products: ShownProduct[],
  registry: Registry,
  text: (s: string) => string
): string[] {
  const measures = saved.measures
  const names = (d: string) => d === GROUP_DIM || d === PRODUCT_DIM
  if (saved.by?.some(names)) return []
  const pinned = saved.filters?.[GROUP_DIM]?.length
    ? saved.filters[GROUP_DIM]
    : saved.filters?.[PRODUCT_DIM]
  const perProductNote = text(
    "Counted per product: a customer holding two products counts in each."
  )
  if (Object.keys(saved.filters ?? {}).some(names)) {
    if (!pinned?.length || !registry.perProduct(measures)) return []
    const label = pinned
      .map(
        (id) =>
          view.offered?.find((p) => p.id === id || p.product_ids.includes(id))
            ?.name ?? productName(products, id)
      )
      .join(", ")
    return (view.offered?.length ?? 0) > 1
      ? [`${text("For")} ${label} ${text("only.")}`, perProductNote]
      : [`${text("For")} ${label} ${text("only.")}`]
  }
  const split = !!result && !!productDim(indexColumns(result.columns).dims)
  if (split && registry.perProduct(measures) && products.length > 1)
    return [perProductNote]
  if (!pickedEntries(view).length) return []
  if (!takesProduct(measures, registry))
    return [
      `${text("Not split by product:")} ${text(unsplitReason(measures, registry))}`,
    ]
  const picked = products.map((p) => p.name).join(", ")
  return [
    products.length === 1
      ? `${text("For")} ${picked} ${text("only.")}`
      : `${text("Summed across selected products:")} ${picked}.`,
  ]
}
