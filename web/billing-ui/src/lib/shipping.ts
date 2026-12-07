import type { DeliveryEstimate, ShippingQuotedOption } from "#orck/client/types"
import { isZeroDecimal } from "#orck/lib/money"

const SHORT_MONTHS = [
  "Jan",
  "Feb",
  "Mar",
  "Apr",
  "May",
  "Jun",
  "Jul",
  "Aug",
  "Sep",
  "Oct",
  "Nov",
  "Dec",
] as const

function parseISODate(iso?: string): { year: number; month: number; day: number } | null {
  if (!iso) return null
  const match = /^(\d{4})-(\d{2})-(\d{2})$/.exec(iso.trim())
  if (!match) return null
  const year = Number(match[1])
  const month = Number(match[2])
  const day = Number(match[3])
  if (month < 1 || month > 12 || day < 1 || day > 31) return null
  return { year, month, day }
}

/**
 * Formats a delivery estimate into a compact human-readable window, e.g.
 * `"Est. Dec 10–12"`, `"Est. Dec 30–Jan 2"`, or `"Est. 3–5 business days"`.
 */
export function formatDeliveryWindow(est?: DeliveryEstimate | null): string | undefined {
  if (!est) return undefined
  const minDate = parseISODate(est.estimated_delivery_min)
  const maxDate = parseISODate(est.estimated_delivery_max)
  if (minDate && maxDate) {
    const minMonth = SHORT_MONTHS[minDate.month - 1]
    const maxMonth = SHORT_MONTHS[maxDate.month - 1]
    if (minDate.year === maxDate.year && minDate.month === maxDate.month) {
      if (minDate.day === maxDate.day) {
        return `Est. ${minMonth} ${minDate.day}`
      }
      return `Est. ${minMonth} ${minDate.day}–${maxDate.day}`
    }
    return `Est. ${minMonth} ${minDate.day}–${maxMonth} ${maxDate.day}`
  }
  if (minDate) {
    return `Est. ${SHORT_MONTHS[minDate.month - 1]} ${minDate.day}`
  }
  if (maxDate) {
    return `Est. by ${SHORT_MONTHS[maxDate.month - 1]} ${maxDate.day}`
  }
  if (est.transit_days_min != null && est.transit_days_max != null) {
    if (est.transit_days_min === est.transit_days_max) {
      return `Est. ${est.transit_days_min} business day${est.transit_days_min === 1 ? "" : "s"}`
    }
    return `Est. ${est.transit_days_min}–${est.transit_days_max} business days`
  }
  if (est.transit_days_max != null) {
    return `Est. up to ${est.transit_days_max} business days`
  }
  return undefined
}

/**
 * Formats one quoted shipping option for display, e.g.
 * `"Standard · $5.99 · Est. Dec 10–12"`.
 */
export function formatShippingOptionLabel(
  option: ShippingQuotedOption,
  formatMoney: (amount: string) => string
): string {
  const price = isZeroDecimal(option.amount) ? "Free" : formatMoney(option.amount)
  const window = formatDeliveryWindow(option.delivery_estimate)
  return window
    ? `${option.display_name} · ${price} · ${window}`
    : `${option.display_name} · ${price}`
}
