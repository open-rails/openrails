// Exact money. Every monetary amount and meter quantity OpenRails serves on
// the wire is a canonical major-unit base-10 decimal string ("9.99", "10",
// "0.0001", "0", "-5.5"), backed internally by an int64 at the currency's or
// unit's scale (from GET /v1/config's currencies and GET /v1/me/config).
// Arithmetic and comparisons scale via BigInt fixed-point, never a JS number;
// only exact decimal strings reach Intl.

// Amount is an exact major-unit base-10 decimal string, e.g. "9.99" or "10".
export type Amount = string

const INT64_MIN = -(1n << 63n)
const INT64_MAX = (1n << 63n) - 1n
export const MAX_UNIT_DECIMALS = 18

const DECIMAL_RE = /^(-?)(\d+)(?:\.(\d+))?$/

interface ParsedDecimal {
  units: bigint
  scale: number
}

export function isUnitDecimals(value: unknown): value is number {
  return (
    typeof value === "number" &&
    Number.isInteger(value) &&
    value >= 0 &&
    value <= MAX_UNIT_DECIMALS
  )
}

// formatScaled renders a signed integer scaled by 10^decimals as the shortest
// exact plain decimal string ("0" for 0n, no trailing zeros, safe for INT64_MIN).
export function formatScaled(value: bigint, decimals: number): Amount {
  if (value === 0n) return "0"
  const negative = value < 0n
  const absolute = negative ? -value : value
  if (decimals <= 0) return `${negative ? "-" : ""}${absolute}`
  const scale = 10n ** BigInt(decimals)
  const fraction = (absolute % scale)
    .toString()
    .padStart(decimals, "0")
    .replace(/0+$/, "")
  return `${negative ? "-" : ""}${absolute / scale}${fraction ? `.${fraction}` : ""}`
}

// decimalToScaled parses a strict major-unit decimal string into a bigint
// scaled by 10^decimals, enforcing int64 bounds and refusing non-zero digits
// past decimals (trailing zeros past decimals are accepted, matching Go's
// catalog.Decimal.ParseInt64).
export function decimalToScaled(
  decimal: unknown,
  decimals: number
): bigint | null {
  if (
    typeof decimal !== "string" ||
    !isUnitDecimals(decimals) ||
    decimal.length > 64
  )
    return null
  const match = DECIMAL_RE.exec(decimal)
  if (!match) return null
  let fraction = match[3] ?? ""
  if (fraction.length > decimals) {
    if (!/^0+$/.test(fraction.slice(decimals))) return null
    fraction = fraction.slice(0, decimals)
  }
  const units =
    BigInt(match[2]) * 10n ** BigInt(decimals) +
    BigInt(fraction.padEnd(decimals, "0") || "0")
  const signed = match[1] ? -units : units
  return signed < INT64_MIN || signed > INT64_MAX ? null : signed
}

function parseDecimal(value: unknown): ParsedDecimal | null {
  if (typeof value !== "string" || value.length > 64) return null
  const match = DECIMAL_RE.exec(value)
  if (!match) return null
  const fraction = (match[3] ?? "").replace(/0+$/, "")
  if (fraction.length > MAX_UNIT_DECIMALS) return null
  const scale = fraction.length
  const units =
    BigInt(match[2]) * 10n ** BigInt(scale) + BigInt(fraction || "0")
  const signed = match[1] ? -units : units
  if (signed < INT64_MIN || signed > INT64_MAX) return null
  return { units: signed, scale }
}

// isAmount reports whether value is a valid wire decimal string within the
// supported precision (at most MAX_UNIT_DECIMALS fractional places) and int64
// scaled magnitude.
export function isAmount(value: unknown): value is Amount {
  return parseDecimal(value) !== null
}

// parseAmount validates a strict major-unit decimal string at decimals scale
// ("9.90" at 6 -> "9.9", "10.00" at 6 -> "10", "-0" -> "0"). Excess non-zero
// fractional precision, scientific notation, whitespace, and int64 overflow at
// decimals are refused.
export function parseAmount(decimal: string, decimals: number): Amount | null {
  const scaled = decimalToScaled(decimal, decimals)
  return scaled === null ? null : formatScaled(scaled, decimals)
}

// amountFromInput validates a major-unit user input at decimals scale and
// returns its canonical major-unit decimal string ("10.50" -> "10.5",
// ".25" -> "0.25", "-0" -> "0"), or null if invalid or out of int64 range.
export function amountFromInput(
  major: string,
  decimals: number
): Amount | null {
  if (!isUnitDecimals(decimals)) return null
  const match = /^([+-]?)(\d*)(?:\.(\d*))?$/.exec(major.trim())
  if (!match || (!match[2] && !match[3]) || (match[3]?.length ?? 0) > decimals)
    return null
  const sign = match[1] === "-" ? "-" : ""
  const whole = match[2] || "0"
  const frac = match[3] ? `.${match[3]}` : ""
  return parseAmount(`${sign}${whole}${frac}`, decimals)
}

function align(
  a: ParsedDecimal,
  b: ParsedDecimal
): { left: bigint; right: bigint; scale: number } {
  const scale = Math.max(a.scale, b.scale)
  return {
    left: a.units * 10n ** BigInt(scale - a.scale),
    right: b.units * 10n ** BigInt(scale - b.scale),
    scale,
  }
}

// compareDecimals compares two exact decimal strings without float conversion.
// Throws RangeError if either argument is not a valid decimal string.
export function compareDecimals(a: Amount, b: Amount): -1 | 0 | 1 {
  const pa = parseDecimal(a)
  const pb = parseDecimal(b)
  if (pa === null || pb === null)
    throw new RangeError(`invalid decimal comparison: ${a}, ${b}`)
  const { left, right } = align(pa, pb)
  return left < right ? -1 : left > right ? 1 : 0
}

export function isZeroDecimal(value: unknown): boolean {
  const parsed = parseDecimal(value)
  return parsed !== null && parsed.units === 0n
}

export function isPositiveDecimal(value: unknown): boolean {
  const parsed = parseDecimal(value)
  return parsed !== null && parsed.units > 0n
}

export function isNegativeDecimal(value: unknown): boolean {
  const parsed = parseDecimal(value)
  return parsed !== null && parsed.units < 0n
}

// negateDecimal returns -amount as a canonical decimal string, or null when
// invalid or outside int64.
export function negateDecimal(amount: Amount): Amount | null {
  const parsed = parseDecimal(amount)
  if (parsed === null) return null
  const negated = -parsed.units
  if (negated < INT64_MIN || negated > INT64_MAX) return null
  return formatScaled(negated, parsed.scale)
}

// absDecimal returns |amount| as a canonical decimal string, or null when
// invalid.
export function absDecimal(amount: Amount): Amount | null {
  const parsed = parseDecimal(amount)
  if (parsed === null) return null
  const absolute = parsed.units < 0n ? -parsed.units : parsed.units
  return formatScaled(absolute, parsed.scale)
}

// addDecimals sums exact major-unit decimal strings; returns null when any
// input is invalid or the scaled sum leaves int64.
export function addDecimals(...amounts: Amount[]): Amount | null {
  if (amounts.length === 0) return "0"
  const parsed: ParsedDecimal[] = []
  let scale = 0
  for (const amount of amounts) {
    const p = parseDecimal(amount)
    if (p === null) return null
    parsed.push(p)
    if (p.scale > scale) scale = p.scale
  }
  let total = 0n
  for (const p of parsed) {
    total += p.units * 10n ** BigInt(scale - p.scale)
  }
  if (total < INT64_MIN || total > INT64_MAX) return null
  return formatScaled(total, scale)
}

// subDecimals computes a - b exactly; returns null when either input is
// invalid or the scaled difference leaves int64.
export function subDecimals(a: Amount, b: Amount): Amount | null {
  const pa = parseDecimal(a)
  const pb = parseDecimal(b)
  if (pa === null || pb === null) return null
  const { left, right, scale } = align(pa, pb)
  const diff = left - right
  if (diff < INT64_MIN || diff > INT64_MAX) return null
  return formatScaled(diff, scale)
}

// decimalToMinorUnits converts a major-unit decimal string to the provider's
// integer minor units (Stripe's `amount`: "12.5" USD at minorDecimals 2 ->
// 1250), or null when the amount is not a whole number of minor units or
// leaves the exact safe-integer range of a JS number.
export function decimalToMinorUnits(
  amount: Amount,
  minorDecimals: number
): number | null {
  const minor = decimalToScaled(amount, minorDecimals)
  if (minor === null) return null
  return minor > BigInt(Number.MAX_SAFE_INTEGER) ||
    minor < -BigInt(Number.MAX_SAFE_INTEGER)
    ? null
    : Number(minor)
}

// Intl.NumberFormat formats a decimal string exactly only since ECMA-402 2023
// (Chrome/Edge 106, Firefox 116, Safari 15.4); older engines coerce it through
// Number. Probed once with 2^53 + 1, which a Number cannot hold.
export const intlFormatsDecimalStringsExactly: boolean = (() => {
  try {
    return (
      new Intl.NumberFormat("en", { useGrouping: false }).format(
        "9007199254740993" as `${number}`
      ) === "9007199254740993"
    )
  } catch {
    return false
  }
})()

// Below 10^15 scaled units a Number-coerced decimal still rounds back to the
// exact digits at every registry scale; from 10^15 the coerced value can differ
// in the last digit, so a legacy engine refuses instead of misformatting.
export const LEGACY_EXACT_UNITS = 10n ** 15n

// formatAmount renders an exact major-unit decimal amount in its currency for
// the buyer. It never passes money through a JS number; an amount it cannot
// show exactly is refused with a visible notice rather than a rounded figure.
export function formatAmount(
  amount: Amount | null | undefined,
  currency: string,
  decimals: number,
  locale?: string
): string {
  const code = currency.trim().toUpperCase()
  const units = decimalToScaled(amount, decimals)
  if (units === null || !isUnitDecimals(decimals))
    return `${code} amount exceeds the exact display range`
  if (
    !intlFormatsDecimalStringsExactly &&
    (units >= LEGACY_EXACT_UNITS || units <= -LEGACY_EXACT_UNITS)
  )
    return `${code} amount exceeds this browser's exact display range`
  const decimal = formatScaled(units, decimals) as `${number}`
  try {
    return new Intl.NumberFormat(locale, {
      style: "currency",
      currency: code,
      maximumFractionDigits: decimals,
    }).format(decimal)
  } catch {
    return `${decimal} ${code}`
  }
}
