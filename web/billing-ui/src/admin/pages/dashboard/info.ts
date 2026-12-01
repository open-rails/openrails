// What a tile's info says: what its number is, the window it covers, what
// it assumes, and why a value it cannot know reads "—".
import type {
  MetricsResult,
  QueryMetricsParams,
  Widget,
} from "#orck/admin/lib/api/metrics"

import {
  GROUP_DIM,
  PRODUCT_DIM,
  collectedRevenue,
  undatedText,
  type Undated,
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
import { measureLabel, type Registry } from "./registry"

export interface TileInfo {
  what: string
  window?: string
  // figures are the numbers behind the headline: how it is reached, or its
  // parts.
  figures: { key: string; label: string; value: string; tip?: string }[]
  notes: string[]
}

// MEASURE_INFO says what the overview's measures are, in plain words.
const MEASURE_INFO: Record<string, string> = {
  expected_renewal_revenue:
    "What existing subscribers' renewals are expected to bring: what is due, less the cancels and downgrades already scheduled, less the cancels and failed payments expected. New sales are left out.",
  mrr: "Monthly recurring revenue: each live subscription's price as a monthly amount.",
  cmrr: "MRR less the cancels and downgrades already scheduled.",
  renewals_due:
    "What existing subscribers' renewals in the window would charge at their current price.",
  scheduled_renewal_loss:
    "What the cancels and downgrades already scheduled take off the renewals due.",
  expected_renewal_loss:
    "What expected cancels and failed payments take off the rest.",
  mrr_at_risk:
    "MRR of subscriptions in dunning (a renewal declined or needs a new card), of delinquent customers, or whose card expires before the renewal.",
  unconfirmed_mrr:
    "MRR of subscriptions their provider hasn't confirmed: imported and not read yet, or read without an answer. It is not counted as at risk.",
  mrr_movements:
    "How much MRR changed: new, expansion and reactivation, less contraction and churn. Opening is the MRR of subscriptions whose start no source recorded, from their first evidence: not new.",
  net_expansion_mrr:
    "What customers already paying as the window began added or gave up without leaving: upgrades less downgrades, between plans or products, seat changes and price changes, and products added or dropped while others stay. New customers, comebacks and cancels are left out, so is a subscription whose start no source recorded. Negative when downgrades outweigh upgrades.",
  net_expansion_rate:
    "Net expansion MRR as a share of what those customers paid as the window began: the part of net revenue retention that is not churn. Negative when downgrades outweigh upgrades.",
  entry_arpa:
    "The average MRR a new customer began with: their first subscriptions' monthly amount over the new customers. Comebacks and subscriptions whose start no source recorded are left out.",
  entries:
    "New customers by the plan they began on. Comebacks and subscriptions whose start no source recorded are left out.",
  first_upgrade_days:
    "The median days from a customer's first payment to their first upgrade, of the customers who first upgraded in the window. Customers whose start no source recorded are left out.",
  plan_move_rate:
    "Of the subscriptions on each plan as the window began, the share that moved to another plan in it: upgrades and downgrades, between a product's prices or between products. A new subscription's move, a cancel and a subscription whose start no source recorded are left out.",
  plan_moves:
    "Subscriptions that moved to another plan in the window, of those on a plan as it began.",
  nrr: "Revenue kept from the customers already paying as the window began, with their upgrades and downgrades, new customers left out. For a one-product merchant it is close to 1 minus the churn rates, but weighted by revenue, not by people.",
  recognized_revenue: "Revenue earned in the window.",
  cash: "Cash collected in the window, less refunds, chargebacks and fees.",
  members:
    "Everyone holding access: from a subscription, a grant or comp, or a purchase. Each person counts once, in the first state that holds.",
  subscriber_churn_rate:
    "Customers who stopped paying, of those subscribed as the window began.",
  first_try_rebill_approval_rate:
    "Renewals whose first attempt was approved, of those attempted.",
  rebill_rate: "Renewals paid, of those that came due and closed.",
  authorization_rate: "Charges approved, of those the issuer answered.",
  issuer_discretion_decline_rate:
    "Declines at the issuer's discretion, of the charges the issuer answered.",
  vamp_ratio:
    "Visa's fraud and dispute ratio, as its monitoring program counts it.",
  refund_rate: "Refunds as a share of sales.",
  checkout_conversion_rate: "Checkouts paid, of those started.",
}

const MOVEMENT_INFO: Record<string, string> = {
  new: "Customers whose first subscription began in the window. A subscription whose start no source recorded opens instead: it is never new.",
  reactivation:
    "Customers who came back: a subscription began after a time with none.",
}

const CHURN_INFO: Record<string, string> = {
  voluntary:
    "Customers who canceled (their own decision or the merchant's), of those subscribed as the window began.",
  involuntary:
    "Customers lost to failed payments, of those subscribed as the window began.",
}

// day is an instant's date in the result's timezone; last is a range's last
// instant before its exclusive end.
function dates(result?: MetricsResult) {
  const zone = result?.timezone ?? "UTC"
  const day = (iso: string) =>
    new Date(iso).toLocaleDateString(undefined, {
      month: "short",
      day: "numeric",
      timeZone: zone,
    })
  const last = (iso: string) => new Date(Date.parse(iso) - 1).toISOString()
  return {
    span: (r: { from: string; to: string }) =>
      `${day(r.from)} – ${day(last(r.to))}`,
    at: (iso: string) => day(last(iso)),
  }
}

// tileInfo explains a widget as its result reads; collected is a
// forecast's comparison, products those it covers. text translates.
export function tileInfo(
  widget: Widget,
  result: MetricsResult | undefined,
  registry: Registry,
  text: (s: string) => string,
  {
    currency,
    collected,
    undated,
    products,
  }: {
    currency?: string
    collected?: MetricsResult
    undated?: Undated | null
    products?: ShownProduct[]
  } = {}
): TileInfo {
  const measures = widget.query.measures
  const first = measures[0] ?? ""
  const churn = widget.query.filters?.churn_type
  const movement = widget.query.filters?.movement
  const state = widget.query.filters?.member_state
  const described =
    first === "subscriber_churn_rate" && churn?.length === 1
      ? CHURN_INFO[churn[0]]
      : first === "subscriber_movements" && movement?.length === 1
        ? MOVEMENT_INFO[movement[0]]
        : first === "members" && state?.length === 1
          ? dimValue("member_state", state[0])?.tip
          : MEASURE_INFO[first]
  const what = described
    ? text(described)
    : (registry.measure(first)?.description.split(/[;:]/)[0] ??
      measureLabel(first))
  const info: TileInfo = { what, figures: [], notes: [] }
  if (!result) return info

  const d = dates(result)
  const snapshot = measures.every(
    (m) => registry.measure(m)?.class === "snapshot"
  )
  const series = result.columns.some((c) => c.kind === "time")
  const unit = registry.measure(first)?.unit
  if (widget.viz === "forecast") {
    const days = Math.round(
      (Date.parse(result.range.to) - Date.parse(result.range.from)) / 86_400_000
    )
    info.window = `${text("Next")} ${days} ${text("days")}: ${text("renewals due")} ${d.span(result.range)}.`
  } else if (snapshot && !series)
    info.window = `${text("At")} ${d.at(result.range.to)}.`
  else if (series) info.window = `${text("Window:")} ${d.span(result.range)}.`
  else if (registry.measure(first)?.class === "median")
    info.window = `${text("The median over")} ${d.span(result.range)}.`
  else if (unit === "ratio")
    info.window = `${text("The rate over")} ${d.span(result.range)}${
      first === "subscriber_churn_rate" ? `, ${text("as a monthly rate")}` : ""
    }.`
  else info.window = `${text("The total over")} ${d.span(result.range)}.`

  const idx = indexColumns(result.columns)
  const row = result.rows[0]
  const cell = (name: string) => {
    const m = idx.measures.find((x) => x.name === name)
    return m && row ? row[m.index] : null
  }
  if (widget.viz === "forecast") {
    const column = (name: string) => {
      const m = idx.measures.find((x) => x.name === name)
      return m ? result.columns[m.index] : undefined
    }
    const period = idx.measures
      .map((m) => result.columns[m.index]?.period)
      .find(Boolean)
    const months = period ? d.span(period) : ""
    const money = (v: MetricsResult["rows"][number][number]) =>
      formatMeasure(v, "money", rowCurrency(row ?? [], idx, currency))
    // What comes off reads as minus, an upgrade's gain as plus.
    const less = (name: string) => {
      const v = cell(name)
      if (v === null) return "—"
      const n = Number(v)
      return `${n > 0 ? "−" : n < 0 ? "+" : ""}${money(String(Math.abs(n)))}`
    }
    const steps: [string, string, string, string?][] = [
      [
        "renewals_due",
        "Due",
        money(cell("renewals_due")),
        text("Renewals with a date, at their current price."),
      ],
      [
        "scheduled_renewal_loss",
        "Scheduled cancels and downgrades",
        less("scheduled_renewal_loss"),
      ],
      [
        "expected_renewal_loss",
        "Expected cancels and failed payments",
        less("expected_renewal_loss"),
      ],
      [
        "expected_renewal_revenue",
        "Expected",
        money(cell("expected_renewal_revenue")),
      ],
    ]
    for (const [key, label, value, tip] of steps)
      if (idx.measures.some((m) => m.name === key))
        info.figures.push({ key, label: text(label), value, tip })
    const cancels = cell("expected_cancel_rate")
    const paid = cell("expected_rebill_rate")
    const lost = cell("expected_involuntary_rate")
    if (idx.measures.some((m) => m.name === "expected_cancel_rate"))
      info.figures.push({
        key: "expected_cancel_rate",
        label: text("Cancel rate"),
        value: `${formatMeasure(cancels, "ratio")} ${text("a month")}`,
        tip: `${text("Voluntary churn, cancels already scheduled left out,")} ${months}`,
      })
    if (paid !== null) {
      const reported = column("expected_rebill_rate")?.reported
      info.figures.push({
        key: "expected_rebill_rate",
        label: text("Renewals paid"),
        value: formatMeasure(paid, "ratio"),
        tip: reported
          ? `${text("Renewal outcomes,")} ${months}; ${reported.renewals} ${text("of")} ${reported.all} ${text("from legacy records, not yet confirmed by their provider")}`
          : `${text("Renewal outcomes,")} ${months}`,
      })
    } else if (idx.measures.some((m) => m.name === "expected_involuntary_rate"))
      info.figures.push({
        key: "expected_involuntary_rate",
        label: text("Failed payments"),
        value: `${formatMeasure(lost, "ratio")} ${text("a month")}`,
        tip: `${text("Involuntary churn,")} ${months}: ${text("no renewal outcome is known yet")}`,
      })
    if (undated)
      info.figures.splice(1, 0, {
        key: "estimated_renewals_due",
        label: text("Estimated from MRR, no confirmed date"),
        value: money(undated.estimated),
        tip: undatedText(undated, money(undated.mrr), text),
      })
    if (collected) {
      const brought = collectedRevenue(collected)
      info.figures.push({
        key: "collected",
        label: text("Collected over the range"),
        value: brought === null ? "—" : money(brought),
        tip:
          brought === null && collected.known_through
            ? `${text("Its provider's record runs to")} ${d.at(collected.known_through)}: ${text("no comparison yet")}`
            : `${text("Renewals paid")} ${d.span(collected.range)}`,
      })
    }
    info.notes.push(
      text(
        "Expected = due − scheduled − expected: each renewal kept at the cancel rate for the months until it, and paid at the renewals-paid rate (else one less the failed-payment rate)."
      )
    )
    if (undated)
      info.notes.push(
        text(
          "A renewal with no confirmed date counts its MRR for each month of the window, at the same rates; a read of its provider dates it."
        )
      )
    if (!row && !undated)
      info.notes.push(text("Nothing is due in this window."))
    else if (cancels === null)
      info.notes.push(
        `${text("Unknown until there is subscriber history: nobody was subscribed as")} ${months} ${text("began.")}`
      )
    else if (cell(first) === null)
      info.notes.push(text("Unknown: a rate it assumes has no history."))
    return info
  }
  if (widget.viz === "breakdown") {
    // Split by product, each product's parts in turn, named by it.
    const product = productDim(idx.dims)
    const dim = idx.dims.find((d) => !isProductDim(d.name))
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
      const order = (own: Map<string, number>) =>
        registry.values([measure.name], dim.name) ?? [...own.keys()]
      const ids = [
        ...(products ?? []).map((p) => p.id).filter((id) => counts.has(id)),
        ...[...counts.keys()].filter(
          (id) => !products?.some((p) => p.id === id)
        ),
      ]
      for (const id of ids) {
        const own = counts.get(id)!
        const named = product && counts.size > 1
        for (const v of order(own))
          if ((own.get(v) ?? 0) > 0)
            info.figures.push({
              key: `${id}:${v}`,
              label: named
                ? `${productName(products, id)}: ${text(dimValueLabel(dim.name, v))}`
                : text(dimValueLabel(dim.name, v)),
              value: formatMeasure(own.get(v) ?? 0, measure.unit),
              tip: dimValue(dim.name, v)?.tip
                ? text(dimValue(dim.name, v)!.tip)
                : undefined,
            })
      }
    }
    info.notes.push(
      text(
        product
          ? "Each product's states add up to its total, each member in the first that holds."
          : "The states add up to the total, each member in the first that holds."
      )
    )
  }
  if (
    first === "mrr_at_risk" &&
    widget.query.filters?.risk_reason &&
    !widget.query.filters.risk_reason.includes("unverified")
  )
    info.notes.push(
      text(
        "Subscriptions their provider hasn't confirmed are not counted here."
      )
    )
  const atRisk =
    first === "mrr_at_risk"
      ? idx.measures.map((m) => result.columns[m.index]?.reported).find(Boolean)
      : undefined
  if (atRisk)
    info.notes.push(
      `${text("From legacy records, not yet confirmed by NMI:")} ${atRisk.renewals} ${text("of")} ${atRisk.all} ${text("at risk, their renewal declined.")}`
    )
  if (widget.chart)
    info.notes.push(
      `${text("Its chart:")} ${lowerFirst(text(widget.chart.label))}.`
    )
  if (first === "subscriber_churn_rate" && churn)
    info.notes.push(
      text(
        "Churn with no recorded reason and chargebacks show beneath, when there are any."
      )
    )
  const term = termOf(first)
  if (term) info.notes.push(`${text("Its standard name:")} ${text(term)}.`)
  if (widget.viz === "kpi" || widget.viz === "stat") {
    if (widget.query.compare && !series)
      info.notes.push(
        snapshot
          ? text(
              "Its change: the net movement over the range, what an import opened left out; the percentage is of the level less it."
            )
          : text("Its change: from the same window just before.")
      )
    if (
      registry.measure(first)?.class === "median" &&
      (!row || cell(first) === null)
    )
      info.notes.push(text("Unknown: nothing in this window to measure."))
    else if (unit === "ratio" && (!row || cell(first) === null))
      info.notes.push(
        text("Unknown: nothing in this window to measure it against.")
      )
    else if (!row && unit === "money")
      info.notes.push(text("Nothing recorded in this window."))
  }
  return info
}

// UNSPLIT says why a measure has no product: one charge may pay for
// several, a network's monitor counts the merchant whole, usage is metered
// per customer.
const UNSPLIT: Record<string, string> = {
  attempts: "one charge may cover several products.",
  authorization_rate: "one charge may cover several products.",
  issuer_discretion_decline_rate: "one charge may cover several products.",
  vamp_count: "the card networks' monitors count the merchant's whole.",
  vamp_sales: "the card networks' monitors count the merchant's whole.",
  ecm_count: "the card networks' monitors count the merchant's whole.",
  ecm_prior_sales: "the card networks' monitors count the merchant's whole.",
  usage_charged: "usage is metered per customer, not per product.",
  usage_units: "usage is metered per customer, not per product.",
  active_customers: "usage is metered per customer, not per product.",
  limits_reached: "usage is metered per customer, not per product.",
  customers_at_depletion_risk:
    "usage is metered per customer, not per product.",
}

// productNotes say how a tile reads the page's products: per product, its
// own customers; summed across those picked; or not split at all, and why.
// A widget whose saved query names a product keeps to it.
export function productNotes(
  saved: QueryMetricsParams,
  result: MetricsResult | undefined,
  view: ProductView,
  products: ShownProduct[],
  registry: Registry,
  text: (s: string) => string
): string[] {
  const names = (d: string) => d === GROUP_DIM || d === PRODUCT_DIM
  if (saved.by?.some(names) || Object.keys(saved.filters ?? {}).some(names))
    return []
  const measures = saved.measures
  const split = !!result && !!productDim(indexColumns(result.columns).dims)
  if (split && registry.perProduct(measures) && products.length > 1)
    return [
      text(
        "Each product's own customers: a customer holding two products counts in each; a move from one product to another is churn on the first and a new customer on the second."
      ),
    ]
  if (!pickedEntries(view).length) return []
  if (!takesProduct(measures, registry)) {
    const reason =
      measures.map((m) => UNSPLIT[m]).find(Boolean) ??
      (measures.some((m) => registry.measure(m)?.program)
        ? "the card networks' monitors count the merchant's whole."
        : "it covers every product.")
    return [`${text("Not split by product:")} ${text(reason)}`]
  }
  const picked = products.map((p) => p.name).join(", ")
  return [
    products.length === 1
      ? `${text("For")} ${picked} ${text("only.")}`
      : `${text("Summed across the selected products:")} ${picked}.`,
  ]
}

// lowerFirst starts a label mid-sentence, its acronyms kept (MRR).
function lowerFirst(label: string): string {
  return label.charAt(0).toLowerCase() + label.slice(1)
}
