import type {
  CardSummary,
  CurrencyScales,
  Invoice,
  Payment,
  FixedPrice,
  Subscription,
} from "../client/types"
import type { Translator } from "../i18n/messages"
import { cardBrandLabel } from "../lib/card-brands"
import { formatAmount } from "../lib/money"
import { accessLabel, everyLabel } from "../lib/period"

export function formatDate(
  value: string | null | undefined,
  locale?: string
): string | null {
  if (!value) return null
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return null
  try {
    return new Intl.DateTimeFormat(locale, { dateStyle: "medium" }).format(date)
  } catch {
    return date.toISOString().slice(0, 10)
  }
}

/** Exact money, or null while the currency's scale is unknown. */
export function formatMoney(
  amount: string | null | undefined,
  currency: string,
  scales: CurrencyScales,
  locale?: string
): string | null {
  if (!amount) return null
  const decimals = scales[currency.toUpperCase()]
  if (decimals === undefined) return null
  return formatAmount(amount, currency, decimals, locale)
}

/** "every 30 days", "30 days of access" or "one-time". */
export function intervalLabel(
  price: Pick<FixedPrice, "fixed"> | null | undefined,
  m: Translator
): string | null {
  if (!price) return null
  if (price.fixed.billing_interval_months)
    return m.plural("interval.every.month", price.fixed.billing_interval_months)
  if (price.fixed.billing_interval_hours)
    return everyLabel(price.fixed.billing_interval_hours, m)
  return (
    accessLabel(price.fixed.access_duration_hours, m) ?? m.t("interval.once")
  )
}

export function subscriptionName(s: Subscription, { t }: Translator): string {
  return (
    s.product?.display_name?.trim() ||
    s.price?.key?.trim() ||
    t("subscriptions.fallbackName")
  )
}

/**
 * What a payment bought, from the frozen lines of the invoice it settles: their
 * names and, for one recurring line, its cadence. Without its invoice, the kind.
 */
export function paymentItem(
  p: Payment,
  invoice: Invoice | undefined,
  m: Translator
): { name: string; detail: string | null } {
  const names = [
    ...new Set(
      (invoice?.lines ?? []).map((l) => l.description.trim()).filter(Boolean)
    ),
  ]
  const line = invoice?.lines.length === 1 ? invoice.lines[0] : undefined
  return {
    name:
      names.join(", ") ||
      m.t(p.subscription_id ? "history.subscription" : "history.purchase"),
    detail: line?.billing_interval_months
      ? m.plural("interval.every.month", line.billing_interval_months)
      : line?.billing_interval_hours
        ? everyLabel(line.billing_interval_hours, m)
        : null,
  }
}

export function brandName(brand: string | null | undefined, fallback: string) {
  return cardBrandLabel(brand) ?? fallback
}

/** "Visa •••• 4242 · 12/30"; the brand alone when no digits are known. */
export function cardText(
  card: CardSummary | null | undefined,
  m: Translator
): string {
  const brand = brandName(card?.brand, m.t("paymentMethods.fallbackBrand"))
  if (!card?.last4) return brand
  const label = m.t("paymentMethods.cardLabel", { brand, last4: card.last4 })
  const expires = expiry(card)
  return expires ? `${label} · ${expires}` : label
}

export function expiry(card: CardSummary | null | undefined): string | null {
  if (!card?.exp_month || !card.exp_year) return null
  return `${String(card.exp_month).padStart(2, "0")}/${String(card.exp_year).slice(-2)}`
}

export const LIVE_STATUSES = new Set([
  "active",
  "pending",
  "past_due",
  "awaiting_method",
  "unverified",
])

/**
 * A current subscription, or a canceled subscription retaining paid access:
 * `access` is the window the server found live when it answered, so the
 * device's clock decides nothing.
 */
export const isLive = (s: Subscription) =>
  LIVE_STATUSES.has(s.status) || (s.status === "canceled" && !!s.access)

/** Future billing has stopped or cancellation is scheduled. */
export const isEnding = (s: Subscription) =>
  isLive(s) &&
  (!!s.cancel_at_period_end || !!s.cancel_scheduled || s.status === "canceled")

/** A subscription OpenRails could move to another plan of its tier group. */
export const changeable = (s: Subscription) =>
  (s.status === "active" || s.status === "past_due") &&
  !s.cancel_at_period_end &&
  !s.cancel_scheduled &&
  !s.cancel_portal_url &&
  !!s.product?.tier_group

export type StatusTone = "success" | "warning" | "destructive" | "neutral"

const TONE: Record<string, StatusTone> = {
  active: "success",
  succeeded: "success",
  paid: "success",
  default: "neutral",
  draft: "neutral",
  open: "warning",
  pending: "warning",
  past_due: "warning",
  awaiting_method: "warning",
  cancel_scheduled: "warning",
  expiring_soon: "warning",
  needs_attention: "warning",
  requires_reconsent: "warning",
  unverified: "warning",
  unconfirmed: "warning",
  partially_refunded: "neutral",
  failed: "destructive",
  expired: "destructive",
  uncollectible: "destructive",
  canceled: "neutral",
  void: "neutral",
  ended: "neutral",
  revoked: "neutral",
  refunded: "neutral",
}

export const statusTone = (status: string): StatusTone =>
  TONE[status] ?? "neutral"

// The package ships no preflight, so account surfaces zero UA text margins.
export const RESET =
  "[&_h2]:m-0 [&_p]:m-0 [&_ul]:m-0 [&_ul]:list-none [&_ul]:p-0 [&_table]:border-spacing-0"
