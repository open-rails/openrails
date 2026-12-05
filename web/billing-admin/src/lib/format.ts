import type { CardDetails, CustomerContact } from "@openrails/billing-ui/wire"
import { cardBrandLabel } from "@openrails/billing-ui/client"
import { OPENRAILS_CURRENCY_SCALES as currencyUnits } from "@openrails/billing-ui/wire"
import {
  absDecimal,
  addDecimals,
  compareDecimals,
  decimalToScaled,
  formatScaled,
  intlFormatsDecimalStringsExactly,
  isAmount,
  isNegativeDecimal,
  isPositiveDecimal,
  isUnitDecimals,
  isZeroDecimal,
  negateDecimal,
  parseAmount,
  subDecimals,
} from "@openrails/billing-ui/client"

export {
  absDecimal,
  addDecimals,
  compareDecimals,
  intlFormatsDecimalStringsExactly,
  isAmount,
  isNegativeDecimal,
  isPositiveDecimal,
  isZeroDecimal,
  negateDecimal,
  parseAmount,
  subDecimals,
}

// Money on the wire is an exact major-unit base-10 decimal string ("9.99",
// "10", "0.0001"). Chart axes may also pass a finite major-unit JS number.
export type MoneyAmount = number | string

const INT64_MIN = -(1n << 63n)
const INT64_MAX = (1n << 63n) - 1n

// Below 10^15 scaled units a Number-coerced decimal still rounds back to the
// exact digits at every registry scale; from 10^15 the coerced value can differ
// in the last digit, so a legacy engine refuses instead of misformatting.
const LEGACY_EXACT_UNITS = 10n ** 15n

// currencyScale is the engine registry's decimal precision (generated from
// billing.Currencies).
export function currencyScale(currency: string): number | undefined {
  const code = currency.trim().toUpperCase()
  return Object.hasOwn(currencyUnits, code)
    ? currencyUnits[code as keyof typeof currencyUnits]
    : undefined
}

export const supportedCurrencies = Object.keys(currencyUnits)

function formatNumberOrDecimal(
  amount: MoneyAmount,
  decimals: number,
  format: (value: number | `${number}`) => string,
  refuse: (reason: "range" | "browser") => string
): string {
  if (!isUnitDecimals(decimals)) return refuse("range")
  if (typeof amount === "number") {
    if (!Number.isFinite(amount) || Math.abs(amount) >= 1e15)
      return refuse("range")
    return format(amount)
  }
  const units = decimalToScaled(amount, decimals)
  if (units === null) return refuse("range")
  if (
    !intlFormatsDecimalStringsExactly &&
    (units >= LEGACY_EXACT_UNITS || units <= -LEGACY_EXACT_UNITS)
  )
    return refuse("browser")
  return format(formatScaled(units, decimals) as `${number}`)
}

// formatUnits formats a major-unit decimal amount at an explicit scale without
// passing wire strings through a JS number; an engine without exact
// decimal-string Intl refuses amounts it cannot hold.
export function formatUnits(
  amount: MoneyAmount,
  currency: string,
  decimals: number,
  // digits rounds the display to fewer decimals than the scale carries.
  digits = decimals
): string {
  const code = currency.trim().toUpperCase()
  return formatNumberOrDecimal(
    amount,
    decimals,
    (value) => {
      if (/^[A-Z]{3}$/.test(code))
        return new Intl.NumberFormat(undefined, {
          style: "currency",
          currency: code,
          maximumFractionDigits: digits,
        }).format(value)
      const number = new Intl.NumberFormat(undefined, {
        maximumFractionDigits: digits,
      }).format(value)
      return `${number} ${currency}`
    },
    (reason) =>
      reason === "browser"
        ? `${currency} amount exceeds this browser's exact display range`
        : `${currency} amount exceeds the exact display range`
  )
}

// MerchantUnits are the merchant's own units by code: each one's scale and
// name.
export type MerchantUnits = Record<string, { scale: number; name: string }>

// merchantUnits are the units a merchant declares, by code.
export function merchantUnits(
  currencies: { code: string; scale: number; name: string }[] | undefined
): MerchantUnits {
  return Object.fromEntries(
    (currencies ?? []).map((u) => [
      u.code.toUpperCase(),
      { scale: u.scale, name: u.name || u.code },
    ])
  )
}

// formatSummaryAmount is money in a chart or tile: one of the merchant's
// units at its scale with its name, a fiat amount to its minor unit
// (cents), any other to four decimals. Exact amounts are formatNativeAmount's.
export function formatSummaryAmount(
  amount: MoneyAmount,
  currency: string,
  units: MerchantUnits = {}
): string {
  const unit = units[currency.trim().toUpperCase()]
  if (unit) {
    return formatNumberOrDecimal(
      amount,
      unit.scale,
      (value) => {
        const number = new Intl.NumberFormat(undefined, {
          minimumFractionDigits: unit.scale,
          maximumFractionDigits: unit.scale,
        }).format(value)
        return `${number} ${unit.name}`
      },
      (reason) =>
        reason === "browser"
          ? `${currency} amount exceeds this browser's exact display range`
          : `${currency} amount exceeds the exact display range`
    )
  }
  const scale = currencyScale(currency)
  if (scale === undefined) return formatNativeAmount(amount, currency)
  const code = currency.trim().toUpperCase()
  const digits = Intl.supportedValuesOf("currency").includes(code)
    ? new Intl.NumberFormat(undefined, {
        style: "currency",
        currency: code,
      }).resolvedOptions().maximumFractionDigits!
    : 4
  return formatUnits(amount, currency, scale, Math.min(digits, scale))
}

// formatNativeAmount formats a major-unit decimal amount at its currency's
// registered scale.
export function formatNativeAmount(
  amount: MoneyAmount,
  currency: string
): string {
  const scale = currencyScale(currency)
  return scale === undefined
    ? `Amount in unregistered currency ${currency || "(none)"}`
    : formatUnits(amount, currency, scale)
}

// formatStoredAmount formats native units of currency, as incident evidence
// and history record them (stored, never the wire's decimals).
export function formatStoredAmount(native: string, currency: string): string {
  const scale = currencyScale(currency)
  if (scale === undefined) return `Amount in unregistered currency ${currency || "(none)"}`
  if (!/^-?\d+$/.test(native)) return `${currency} amount is not native units`
  return formatUnits(formatScaled(BigInt(native), scale), currency, scale)
}

// UnitScales are the merchant's own units' scales, by code.
export type UnitScales = Record<string, number>

// unitScales are the units a customer's balances name.
export function unitScales(
  balances: { currency: string; unit: { scale: number } | null }[]
): UnitScales {
  return Object.fromEntries(
    balances.flatMap((b) =>
      b.unit ? [[b.currency.toUpperCase(), b.unit.scale]] : []
    )
  )
}

// declaredUnits are the scales of the units a merchant declares.
export function declaredUnits(
  currencies: { code: string; scale: number }[] | undefined
): UnitScales {
  return Object.fromEntries(
    (currencies ?? []).map((u) => [u.code.toUpperCase(), u.scale])
  )
}

// formatScaledAmount formats an amount at its currency's scale: one of the
// merchant's units in units, else the registry's.
export function formatScaledAmount(
  amount: MoneyAmount,
  currency: string,
  units: UnitScales
): string {
  const scale = units[currency.trim().toUpperCase()]
  return scale === undefined
    ? formatNativeAmount(amount, currency)
    : formatUnits(amount, currency, scale)
}

// formatBalanceAmount formats one of a balance's amounts: at its unit's scale
// when it counts one of the merchant's own units.
export function formatBalanceAmount(
  amount: MoneyAmount,
  balance: { currency: string; unit: { scale: number } | null }
): string {
  return balance.unit
    ? formatUnits(amount, balance.currency, balance.unit.scale)
    : formatNativeAmount(amount, balance.currency)
}

// amountFromInput validates a major-unit user input at decimals scale and
// returns its canonical major-unit decimal string ("10.50" -> "10.5",
// ".25" -> "0.25", "-0" -> "0"), or null if invalid or out of int64 range.
export function amountFromInput(
  major: string,
  decimals: number
): string | null {
  if (!isUnitDecimals(decimals)) return null
  const match = /^([+-]?)(\d*)(?:\.(\d*))?$/.exec(major.trim())
  if (!match || (!match[2] && !match[3]) || (match[3]?.length ?? 0) > decimals)
    return null
  const value =
    BigInt(match[2] || "0") * 10n ** BigInt(decimals) +
    BigInt((match[3] || "").padEnd(decimals, "0") || "0")
  const signed = match[1] === "-" ? -value : value
  if (signed < INT64_MIN || signed > INT64_MAX) return null
  return formatScaled(signed, decimals)
}

// nativeAmountFromInput validates a major-unit input at the currency's
// registered scale, returning the canonical major-unit decimal wire string.
export function nativeAmountFromInput(
  major: string,
  currency: string
): string | null {
  const scale = currencyScale(currency)
  return scale === undefined ? null : amountFromInput(major, scale)
}

// nativeAmountToInput prefills an editable major-unit amount. A value outside
// the currency's exact range returns "" so an invalid value is never saved.
export function nativeAmountToInput(
  amount: MoneyAmount | undefined,
  currency: string
): string {
  const scale = currencyScale(currency)
  if (amount === undefined || scale === undefined) return ""
  if (typeof amount === "number") {
    if (!Number.isSafeInteger(amount)) return ""
    return parseAmount(String(amount), scale) ?? ""
  }
  return parseAmount(amount, scale) ?? ""
}

// A quantity is an exact decimal in its meter's unit, with at most 6 decimal
// places (matching catalog.UnitScale).
export const QUANTITY_SCALE = 6

// quantityFromInput reads a non-negative decimal in the meter's unit,
// returning its canonical wire decimal string, or null.
export function quantityFromInput(units: string): string | null {
  const parsed = amountFromInput(units, QUANTITY_SCALE)
  return parsed === null || isNegativeDecimal(parsed) ? null : parsed
}

// quantityToInput prefills an editable quantity in the meter's unit.
export function quantityToInput(quantity?: MoneyAmount | null): string {
  if (quantity === undefined || quantity === null) return ""
  if (typeof quantity === "number") {
    if (!Number.isSafeInteger(quantity)) return ""
    return parseAmount(String(quantity), QUANTITY_SCALE) ?? ""
  }
  return parseAmount(quantity, QUANTITY_SCALE) ?? ""
}

// formatQuantity displays a quantity in the meter's unit.
export function formatQuantity(quantity?: MoneyAmount | null): string {
  if (quantity === undefined || quantity === null) return "—"
  return formatNumberOrDecimal(
    quantity,
    QUANTITY_SCALE,
    (value) =>
      new Intl.NumberFormat(undefined, {
        maximumFractionDigits: QUANTITY_SCALE,
      }).format(value),
    () => "quantity exceeds the exact display range"
  )
}

export function formatDate(iso?: string | null): string {
  if (!iso) return "—"
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return "—"
  return d.toLocaleString(undefined, {
    dateStyle: "medium",
    timeStyle: "short",
  })
}

// formatDay is a date without its time: "Dec 2, 2026".
export function formatDay(iso?: string | null): string {
  if (!iso) return "—"
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return "—"
  return d.toLocaleDateString(undefined, { dateStyle: "medium" })
}

// TermsLike is what a subscription bills each cycle (Subscription.terms).
export interface TermsLike {
  amount: string
  currency: string
  interval_months: number | null
  interval_hours: number | null
  monthly_amount: string
}

// formatMoneyCode is an amount to its currency's minor unit with its code:
// "$19.00 USD". Exact amounts are formatNativeAmount's.
export function formatMoneyCode(amount: MoneyAmount, currency: string) {
  return `${formatSummaryAmount(amount, currency)} ${currency.toUpperCase()}`
}

// cycleLabel names a cycle: "month", "3 months", "week", "30 days".
export function cycleLabel(months: number | null, hours: number | null) {
  const n = (count: number, unit: string) =>
    count === 1 ? unit : `${count} ${unit}s`
  if (months) return months % 12 === 0 ? n(months / 12, "year") : n(months, "month")
  if (!hours) return "cycle"
  if (hours % 168 === 0) return n(hours / 168, "week")
  if (hours % 24 === 0) return n(hours / 24, "day")
  return n(hours, "hour")
}

// formatMonthly is what terms bill over a month: "$19.00 USD / month".
export function formatMonthly(terms: TermsLike): string {
  return `${formatMoneyCode(terms.monthly_amount, terms.currency)} / month`
}

// formatCycle is what terms bill each cycle: "$49.00 USD every 3 months".
export function formatCycle(terms: TermsLike): string {
  return `${formatMoneyCode(terms.amount, terms.currency)} every ${cycleLabel(terms.interval_months, terms.interval_hours)}`
}

// formatCard names a card by brand and last four digits.
export function formatCard(
  card?: Pick<CardDetails, "brand" | "last4"> | null
): string {
  return card?.last4
    ? `${cardBrandLabel(card.brand) ?? "Card"} ••••${card.last4}`
    : "—"
}

export function formatCardExpiry(card?: CardDetails | null): string {
  return `${card?.exp_month ?? "??"}/${card?.exp_year ?? "????"}`
}

export function shortId(id: string, n = 8): string {
  return id.length > n ? `${id.slice(0, n)}…` : id
}

// ContactLike is the part of a customer's contact that names it.
export type ContactLike = Pick<
  CustomerContact,
  "username" | "email" | "name"
> | null

// customerLabel names a customer as its merchant knows it: username, then
// email, then name; "" when its contact holds none. A list never names a
// customer by id; its own page shows the id apart.
export function customerLabel(contact?: ContactLike): string {
  return contact?.username || contact?.email || contact?.name || ""
}

const RAIL_NAMES: Record<string, string> = {
  nmi: "NMI",
  stripe: "Stripe",
  ccbill: "CCBill",
  solana: "Solana",
}

// railLabel names a rail as its provider does.
export function railLabel(rail?: string | null): string {
  if (!rail) return "—"
  return RAIL_NAMES[rail] ?? rail.charAt(0).toUpperCase() + rail.slice(1)
}

// totalSpent is what a customer paid, net of refunds and chargebacks, in
// each currency it paid in.
export function totalSpent(customer: {
  payment_summaries: { currency: string; net_paid_amount: string }[]
}): { currency: string; amount: string }[] {
  return customer.payment_summaries
    .filter((s) => !isZeroDecimal(s.net_paid_amount))
    .map((s) => ({ currency: s.currency, amount: s.net_paid_amount }))
}

// timeAgo renders a compact relative time ("3m", "2h", "5d") for feeds like the
// notification bell; falls back to a short date past a week.
export function timeAgo(iso?: string | null): string {
  if (!iso) return ""
  const then = new Date(iso).getTime()
  if (Number.isNaN(then)) return ""
  const secs = Math.round((Date.now() - then) / 1000)
  if (secs < 45) return "just now"
  if (secs < 90) return "1m"
  const mins = Math.round(secs / 60)
  if (mins < 60) return `${mins}m`
  const hours = Math.round(mins / 60)
  if (hours < 24) return `${hours}h`
  const days = Math.round(hours / 24)
  if (days < 7) return `${days}d`
  return new Date(then).toLocaleDateString(undefined, {
    month: "short",
    day: "numeric",
  })
}
