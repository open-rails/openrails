// What a tile's info says: what its number is, the window it covers, what
// it assumes, and why a value it cannot know reads "—".
import type { MetricsResult, Widget } from "#orck/admin/lib/api/metrics"

import {
  dimValue,
  dimValueLabel,
  formatMeasure,
  indexColumns,
  rowCurrency,
} from "./lib"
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
    "The cash the renewals due in this window are expected to bring: what is due, less expected cancels and failed payments. New sales are left out.",
  mrr: "Monthly recurring revenue: each live subscription's price as a monthly amount.",
  cmrr: "MRR less the cancels and downgrades already scheduled.",
  renewals_due:
    "What the renewals due in the window will charge, before cancels and failed payments.",
  mrr_at_risk:
    "MRR of subscriptions in dunning (a renewal declined or needs a new card), of delinquent customers, or whose card expires before the renewal.",
  unconfirmed_mrr:
    "MRR of subscriptions their provider hasn't confirmed: imported and not read yet, or read without an answer. It is not counted as at risk.",
  mrr_movements:
    "How much MRR changed: new, expansion and reactivation, less contraction and churn. Opening is the MRR of subscriptions whose start no source recorded, from their first evidence: not new.",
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

// tileInfo explains a widget as its result reads. text translates.
export function tileInfo(
  widget: Widget,
  result: MetricsResult | undefined,
  registry: Registry,
  text: (s: string) => string,
  currency?: string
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
  if (widget.viz === "forecast")
    info.window = `${text("Renewals due")} ${d.span(result.range)}.`
  else if (snapshot && !result.columns.some((c) => c.kind === "time"))
    info.window = `${text("As of")} ${d.at(result.range.to)}.`
  else info.window = `${text("Window:")} ${d.span(result.range)}.`

  const idx = indexColumns(result.columns)
  const row = result.rows[0]
  const cell = (name: string) => {
    const m = idx.measures.find((x) => x.name === name)
    return m && row ? row[m.index] : null
  }
  if (widget.viz === "forecast") {
    const period = idx.measures
      .map((m) => result.columns[m.index]?.period)
      .find(Boolean)
    const months = period ? d.span(period) : ""
    const cancels = cell("expected_cancel_rate")
    const paid = cell("expected_rebill_rate")
    const money = (name: string) =>
      formatMeasure(cell(name), "money", rowCurrency(row ?? [], idx, currency))
    const steps: [string, string, string, string?][] = [
      ["mrr", "MRR", money("mrr"), text("Monthly recurring revenue now.")],
      [
        "cmrr",
        "Committed MRR",
        money("cmrr"),
        text("MRR less the cancels and downgrades already scheduled."),
      ],
      [
        "renewals_due",
        "Due",
        money("renewals_due"),
        `${text("Renewals due")} ${d.span(result.range)}, ${text("before cancels and failed payments.")}`,
      ],
      [
        "expected_cancel_rate",
        "Cancel rate",
        `${formatMeasure(cancels, "ratio")} ${text("a month")}`,
        `${months} ${text("average")}`,
      ],
      [
        "expected_rebill_rate",
        "Renewals paid",
        formatMeasure(paid, "ratio"),
        `${months} ${text("average")}`,
      ],
    ]
    for (const [key, label, value, tip] of steps)
      if (idx.measures.some((m) => m.name === key))
        info.figures.push({ key, label: text(label), value, tip })
    info.notes.push(text("Expected = due × (1 − cancel rate) × renewals paid."))
    const reported = idx.measures
      .map((m) => result.columns[m.index]?.reported)
      .find(Boolean)
    if (reported)
      info.notes.push(
        `${text("From legacy records, not yet confirmed by NMI:")} ${reported.renewals} ${text("of")} ${reported.all} ${text("renewals.")}`
      )
    if (paid === null)
      info.notes.push(
        text(
          "Unknown until renewals are observed: OpenRails hasn't seen any renewal paid or declined yet (for imported subscriptions, until the provider is read)."
        )
      )
    else if (cancels === null)
      info.notes.push(
        `${text("Unknown until there is subscriber history: nobody was subscribed as")} ${months} ${text("began.")}`
      )
    else if (cell(first) === null)
      info.notes.push(text("Unknown: a rate it assumes has no history."))
    return info
  }
  if (widget.viz === "breakdown") {
    const dim = idx.dims[0]
    const measure = idx.measures[0]
    if (dim && measure) {
      const counts = new Map<string, number>()
      for (const r of result.rows) {
        const key = String(r[dim.index] ?? "")
        counts.set(key, (counts.get(key) ?? 0) + Number(r[measure.index] ?? 0))
      }
      const order = registry.values([measure.name], dim.name) ?? [
        ...counts.keys(),
      ]
      for (const v of order)
        if ((counts.get(v) ?? 0) > 0)
          info.figures.push({
            key: v,
            label: text(dimValueLabel(dim.name, v)),
            value: formatMeasure(counts.get(v) ?? 0, measure.unit),
            tip: dimValue(dim.name, v)?.tip
              ? text(dimValue(dim.name, v)!.tip)
              : undefined,
          })
    }
    info.notes.push(
      text(
        "The states add up to the total, each member in the first that holds."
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
  if (first === "subscriber_churn_rate" && churn)
    info.notes.push(
      text(
        "Churn with no recorded reason and chargebacks show beneath, when there are any."
      )
    )
  const unit = idx.measures[0]?.unit
  if (widget.viz === "kpi" || widget.viz === "stat") {
    if (unit === "ratio" && (!row || cell(first) === null))
      info.notes.push(
        text("Unknown: nothing in this window to measure it against.")
      )
    else if (!row && unit === "money")
      info.notes.push(text("Nothing recorded in this window."))
  }
  return info
}
