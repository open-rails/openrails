import type { Price } from "#orck/wire"
import { formatHours } from "#orba/lib/duration"
import {
  formatNativeAmount,
  formatSummaryAmount,
  isZeroDecimal,
} from "#orba/lib/format"
import { summarizeMeteredPrice } from "./metering-model"

const countFormatter = new Intl.NumberFormat()

export function formatSubscriberCount(count: number): string {
  return countFormatter.format(count)
}

export interface PriceSubscribersDisplay {
  active: number
  pastDue: number
  total: number
  mrrText: string | null
  inlineText: string
}

export function formatPriceSubscribers(
  price: Pick<Price, "subscribers" | "currency">
): PriceSubscribersDisplay | null {
  const subs = price.subscribers
  if (!subs) return null
  const active = subs.active ?? 0
  const pastDue = subs.past_due ?? 0
  const total = active + pastDue
  const hasMRR =
    Boolean(subs.mrr) && Boolean(price.currency) && !isZeroDecimal(subs.mrr!)
  const mrrText =
    hasMRR && subs.mrr && price.currency
      ? `${formatSummaryAmount(subs.mrr, price.currency)}/mo`
      : null
  if (total === 0) {
    return {
      active: 0,
      pastDue: 0,
      total: 0,
      mrrText: null,
      inlineText: "0 subscribers",
    }
  }
  const parts: string[] = []
  if (active > 0) parts.push(`${formatSubscriberCount(active)} active`)
  if (pastDue > 0) parts.push(`${formatSubscriberCount(pastDue)} past due`)
  if (mrrText) parts.push(mrrText)
  return {
    active,
    pastDue,
    total,
    mrrText,
    inlineText: parts.join(" · "),
  }
}

export function sumPriceSubscribers(
  prices: readonly Pick<Price, "subscribers">[]
): { active: number; pastDue: number; total: number } {
  let active = 0
  let pastDue = 0
  for (const p of prices) {
    active += p.subscribers?.active ?? 0
    pastDue += p.subscribers?.past_due ?? 0
  }
  return { active, pastDue, total: active + pastDue }
}

export function priceIntervalLabel(price: Pick<Price, "fixed">): string {
  const fixed = price.fixed
  if (!fixed) return "metered"
  if (fixed.billing_interval_months) {
    const months = fixed.billing_interval_months
    return `every ${months} calendar ${months === 1 ? "month" : "months"}`
  }
  if (fixed.billing_interval_hours)
    return `every ${formatHours(fixed.billing_interval_hours)}`
  if (fixed.access_duration_hours)
    return `${formatHours(fixed.access_duration_hours)} once`
  return "one-time"
}

export function priceAmountLabel(
  price: Pick<Price, "fixed" | "metered" | "currency">
): string {
  if (price.metered) return summarizeMeteredPrice(price)
  if (!price.fixed || !price.currency) return "—"
  const { fixed, currency } = price
  const range = fixed.customer_amount
  if (!range) return formatNativeAmount(fixed.unit_amount, currency)
  return `Customer chooses ${formatNativeAmount(range.min_amount, currency)}–${formatNativeAmount(range.max_amount, currency)}`
}
