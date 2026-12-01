import type { Price } from "#orck/client/generated/wire"
import { formatHours } from "#orck/admin/lib/duration"
import { formatNativeAmount } from "#orck/admin/lib/format"
import { summarizeMeteredPrice } from "./metering-model"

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
