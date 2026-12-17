// Pure BigInt pre-checkout pricing adjustments for PricingTable, BuyButton,
// and ChangePlan. Mirrors OpenRails backend discount eligibility, minor-unit
// quantization (internal/modules/discounts/math.go & service.go), deterministic
// customer-discount ranking, and same-currency fiat credit drawdown.
import { OPENRAILS_CURRENCY_SCALES } from "../client/generated/currencies"
import type {
  CreditBalance,
  CurrencyScales,
  CustomerDiscount,
  Discount,
} from "../client/types"
import {
  compareDecimals,
  decimalToScaled,
  formatScaled,
  isPositiveDecimal,
  isZeroDecimal,
  type Amount,
} from "./money"

/**
 * Built-in rail minor-unit decimals for fiat currencies matching OpenRails'
 * currency registry (`internal/currency/registry.go`). Crypto assets and
 * merchant units settle at their native scale (`shift = 0`).
 */
export const DEFAULT_FIAT_MINOR_DECIMALS: Readonly<Record<string, number>> = {
  AED: 2,
  AUD: 2,
  BRL: 2,
  CAD: 2,
  CHF: 2,
  CNY: 2,
  CZK: 2,
  DKK: 2,
  EUR: 2,
  GBP: 2,
  HKD: 2,
  ILS: 2,
  INR: 2,
  JPY: 0,
  KRW: 0,
  MXN: 2,
  MYR: 2,
  NOK: 2,
  NZD: 2,
  PHP: 2,
  PLN: 2,
  SAR: 2,
  SEK: 2,
  SGD: 2,
  THB: 2,
  TRY: 2,
  USD: 2,
  ZAR: 2,
}

export interface PriceTarget {
  productId: string
  priceId: string
  amount: Amount
  currency: string
  recurring: boolean
  providerOwned?: boolean
  isCredit?: boolean
  shippable?: boolean
}

export interface SelectedDiscount {
  customerDiscount: CustomerDiscount
  discount: Discount
  discountAmount: Amount
  discountedAmount: Amount
  /** True when the discount reduces the first-cycle/purchase amount to 0. */
  isFree: boolean
}

export interface CreditAdjustment {
  currency: string
  availableCredit: Amount
  creditApplied: Amount
  netAfterCredit: Amount
}

export interface PriceAdjustment {
  originalAmount: Amount
  currency: string
  discount: SelectedDiscount | null
  afterDiscountAmount: Amount
  credit: CreditAdjustment | null
  finalAmount: Amount
  /** True when either a discount or fiat credit balance lowers the price. */
  isAdjusted: boolean
  /** True when a recurring price's initial due-today amount is 0. */
  isFreeFirstCycle: boolean
}

function currencyDecimals(code: string, scales?: CurrencyScales): number {
  return scales?.[code] ?? OPENRAILS_CURRENCY_SCALES[code] ?? 6
}

function currencyMinorDecimals(
  code: string,
  minorScales?: CurrencyScales
): number | undefined {
  if (minorScales && code in minorScales) return minorScales[code]
  return DEFAULT_FIAT_MINOR_DECIMALS[code]
}

function isFiatCurrency(code: string, minorScales?: CurrencyScales): boolean {
  if (code in DEFAULT_FIAT_MINOR_DECIMALS) return true
  if (minorScales && code in minorScales) {
    const native = OPENRAILS_CURRENCY_SCALES[code]
    return native !== undefined && minorScales[code] < native
  }
  return false
}

function parseTimestampMs(iso: string | null | undefined): number | null {
  if (!iso) return null
  const ms = Date.parse(iso)
  return Number.isNaN(ms) ? null : ms
}

interface DiscountCandidate {
  customerDiscount: CustomerDiscount
  discount: Discount
  discountUnits: bigint
  netUnits: bigint
  decimals: number
  isFreeShipping: boolean
  expiresMs: number | null
  createdMs: number
}

function compareCandidates(a: DiscountCandidate, b: DiscountCandidate): number {
  if (a.discountUnits !== b.discountUnits) {
    return a.discountUnits > b.discountUnits ? -1 : 1
  }
  if (a.isFreeShipping !== b.isFreeShipping) {
    return a.isFreeShipping ? -1 : 1
  }
  if (a.expiresMs !== b.expiresMs) {
    if (a.expiresMs === null) return 1
    if (b.expiresMs === null) return -1
    return a.expiresMs < b.expiresMs ? -1 : 1
  }
  if (a.createdMs !== b.createdMs) {
    return a.createdMs < b.createdMs ? -1 : 1
  }
  return a.customerDiscount.id < b.customerDiscount.id
    ? -1
    : a.customerDiscount.id > b.customerDiscount.id
      ? 1
      : 0
}

/**
 * Selects the best eligible attached customer discount for a single price,
 * mirroring backend `discounts.ValidateAndPrice` + `SelectCustomerDiscount`.
 */
export function selectDiscountForPrice(
  discounts: readonly CustomerDiscount[] | null | undefined,
  target: PriceTarget,
  scales?: CurrencyScales,
  minorScales?: CurrencyScales,
  nowMs: number = Date.now()
): SelectedDiscount | null {
  if (!discounts || discounts.length === 0) return null
  if (target.recurring && target.providerOwned) return null

  const code = target.currency.trim().toUpperCase()
  const decimals = currencyDecimals(code, scales)
  const subtotalUnits = decimalToScaled(target.amount, decimals)
  if (subtotalUnits === null || subtotalUnits <= 0n) return null

  const minorDecimals = currencyMinorDecimals(code, minorScales)
  const shift =
    minorDecimals !== undefined && decimals > minorDecimals
      ? decimals - minorDecimals
      : 0
  const baseStep = shift > 0 ? 10n ** BigInt(shift) : 1n

  let best: DiscountCandidate | null = null

  for (const cd of discounts) {
    if (cd.status !== "active") continue
    if (cd.checkout_session_id) continue
    const d = cd.discount
    if (!d || d.status !== "active") continue

    const cdExpiresMs = parseTimestampMs(cd.expires_at)
    if (cdExpiresMs !== null && cdExpiresMs <= nowMs) continue
    const redeemByMs = parseTimestampMs(d.redeem_by)
    if (redeemByMs !== null && redeemByMs <= nowMs) continue
    if (
      d.max_redemptions !== null &&
      d.max_redemptions !== undefined &&
      d.times_redeemed >= d.max_redemptions
    ) {
      continue
    }

    const productScope = d.applies_to_product_ids ?? []
    const priceScope = d.applies_to_price_ids ?? []
    if (productScope.length > 0 || priceScope.length > 0) {
      const matchesProduct = productScope.includes(target.productId)
      const matchesPrice = priceScope.includes(target.priceId)
      if (!matchesProduct && !matchesPrice) continue
    }

    if (
      d.min_subtotal_currency &&
      d.min_subtotal_currency.trim().toUpperCase() !== code
    ) {
      continue
    }
    if (d.min_subtotal) {
      try {
        if (compareDecimals(target.amount, d.min_subtotal) < 0) continue
      } catch {
        continue
      }
    }

    let discountUnits = 0n
    let netUnits = subtotalUnits
    let isFreeShipping = false

    if (d.kind === "free_shipping") {
      if (!target.shippable) continue
      isFreeShipping = true
    } else if (d.kind === "percent") {
      if (
        d.percent_bps === null ||
        d.percent_bps === undefined ||
        d.percent_bps < 1 ||
        d.percent_bps > 10000
      ) {
        continue
      }
      const step = subtotalUnits % baseStep === 0n ? baseStep : 1n
      const eligibleUnits = subtotalUnits / step
      const rawDiscount = (eligibleUnits * BigInt(d.percent_bps)) / 10000n
      const capped = rawDiscount > eligibleUnits ? eligibleUnits : rawDiscount
      discountUnits = capped * step
      netUnits = subtotalUnits - discountUnits
    } else if (d.kind === "fixed") {
      if (!d.currency || d.currency.trim().toUpperCase() !== code) continue
      const fixedUnits = decimalToScaled(d.amount, decimals)
      if (fixedUnits === null || fixedUnits <= 0n) continue
      const step =
        subtotalUnits % baseStep === 0n && fixedUnits % baseStep === 0n
          ? baseStep
          : 1n
      const eligibleUnits = subtotalUnits / step
      const fixedSteps = fixedUnits / step
      const capped = fixedSteps > eligibleUnits ? eligibleUnits : fixedSteps
      discountUnits = capped * step
      netUnits = subtotalUnits - discountUnits
    } else {
      continue
    }

    // Mirror backend 100%-off rules:
    // - Credit packs & recurring credit-grant products can never be 100% off.
    // - Forever 100%-off cannot apply to recurring subscriptions.
    // - Finite (once, repeating) 100%-off IS allowed on engine-owned recurring.
    if (netUnits === 0n) {
      if (target.isCredit) continue
      if (target.recurring && d.duration === "forever") continue
    }

    const candidate: DiscountCandidate = {
      customerDiscount: cd,
      discount: d,
      discountUnits,
      netUnits,
      decimals,
      isFreeShipping,
      expiresMs: cdExpiresMs,
      createdMs: parseTimestampMs(cd.created_at) ?? 0,
    }
    if (!best || compareCandidates(candidate, best) < 0) {
      best = candidate
    }
  }

  if (!best) return null

  return {
    customerDiscount: best.customerDiscount,
    discount: best.discount,
    discountAmount: formatScaled(best.discountUnits, best.decimals),
    discountedAmount: formatScaled(best.netUnits, best.decimals),
    isFree: best.netUnits === 0n,
  }
}

/**
 * Computes exact same-currency fiat prepaid credit drawdown against
 * `afterDiscountAmount`. Strictly currency-firewalled: never converts across
 * currencies and ignores merchant custom units.
 */
export function computeCreditAdjustment(
  balances: readonly CreditBalance[] | null | undefined,
  currency: string,
  afterDiscountAmount: Amount,
  scales?: CurrencyScales,
  minorScales?: CurrencyScales
): CreditAdjustment | null {
  if (!balances || balances.length === 0) return null
  const code = currency.trim().toUpperCase()
  if (!isFiatCurrency(code, minorScales)) return null
  if (isZeroDecimal(afterDiscountAmount)) return null

  const decimals = currencyDecimals(code, scales)
  const afterUnits = decimalToScaled(afterDiscountAmount, decimals)
  if (afterUnits === null || afterUnits <= 0n) return null

  let availableUnits = 0n
  for (const balance of balances) {
    if (balance.unit) continue
    if (balance.currency.trim().toUpperCase() !== code) continue
    if (!isPositiveDecimal(balance.available_amount)) continue
    const units = decimalToScaled(balance.available_amount, decimals)
    if (units !== null && units > 0n) {
      availableUnits += units
    }
  }
  if (availableUnits <= 0n) return null

  const appliedUnits =
    availableUnits < afterUnits ? availableUnits : afterUnits
  const netUnits = afterUnits - appliedUnits

  return {
    currency: code,
    availableCredit: formatScaled(availableUnits, decimals),
    creditApplied: formatScaled(appliedUnits, decimals),
    netAfterCredit: formatScaled(netUnits, decimals),
  }
}

/**
 * Computes the complete pre-checkout discount + same-currency fiat credit
 * adjustment for a price.
 */
export function computePriceAdjustment(
  target: PriceTarget,
  options: {
    discounts?: readonly CustomerDiscount[] | null
    creditBalances?: readonly CreditBalance[] | null
    scales?: CurrencyScales
    minorScales?: CurrencyScales
    nowMs?: number
  }
): PriceAdjustment {
  const discount = selectDiscountForPrice(
    options.discounts,
    target,
    options.scales,
    options.minorScales,
    options.nowMs
  )
  const afterDiscountAmount = discount
    ? discount.discountedAmount
    : target.amount
  const credit = target.isCredit
    ? null
    : computeCreditAdjustment(
        options.creditBalances,
        target.currency,
        afterDiscountAmount,
        options.scales,
        options.minorScales
      )
  const finalAmount = credit ? credit.netAfterCredit : afterDiscountAmount
  const isAdjusted =
    (discount !== null && !isZeroDecimal(discount.discountAmount)) ||
    (credit !== null && !isZeroDecimal(credit.creditApplied))
  const isFreeFirstCycle = target.recurring && isZeroDecimal(finalAmount)

  return {
    originalAmount: target.amount,
    currency: target.currency,
    discount,
    afterDiscountAmount,
    credit,
    finalAmount,
    isAdjusted,
    isFreeFirstCycle,
  }
}

/** Formats basis points (e.g. 5000 -> "50%", 1250 -> "12.5%") cleanly. */
export function formatPercentBps(percentBps: number): string {
  const whole = Math.floor(percentBps / 100)
  const frac = percentBps % 100
  if (frac === 0) return `${whole}%`
  const fracStr = String(frac).padStart(2, "0").replace(/0+$/, "")
  return `${whole}.${fracStr}%`
}
