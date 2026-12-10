import { formatNativeAmount } from "#orba/lib/format"
import type { Discount } from "#orck/wire"

export function formatPercentBps(bps: number): string {
  const whole = Math.floor(bps / 100)
  const frac = bps % 100
  if (frac === 0) return `${whole}%`
  return `${whole}.${String(frac).padStart(2, "0").replace(/0+$/, "")}%`
}

export function parsePercentToBps(input: string): number | null {
  const trimmed = input.trim()
  const match = /^(\d{1,3})(?:\.(\d{1,2}))?$/.exec(trimmed)
  if (!match) return null
  const bps = Number(match[1]) * 100 + Number((match[2] ?? "").padEnd(2, "0"))
  return bps >= 1 && bps <= 10000 ? bps : null
}

export function parseOptionalPositiveInt(
  input: string
): { ok: true; value?: number } | { ok: false } {
  const trimmed = input.trim()
  if (!trimmed) return { ok: true, value: undefined }
  if (!/^\d+$/.test(trimmed)) return { ok: false }
  const n = Number(trimmed)
  if (!Number.isSafeInteger(n) || n <= 0) return { ok: false }
  return { ok: true, value: n }
}

export function toDatetimeLocal(iso: string | null | undefined): string {
  if (!iso) return ""
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ""
  const pad = (n: number) => String(n).padStart(2, "0")
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`
}

export function fromDatetimeLocal(value: string): string | undefined {
  const trimmed = value.trim()
  if (!trimmed) return undefined
  const d = new Date(trimmed)
  return Number.isNaN(d.getTime()) ? undefined : d.toISOString()
}

export function formatDiscountTerms(d: Discount): string {
  if (d.kind === "percent" && d.percent_bps !== null) {
    return `${formatPercentBps(d.percent_bps)} off`
  }
  if (d.kind === "fixed" && d.amount !== null && d.currency) {
    return `${formatNativeAmount(d.amount, d.currency)} off`
  }
  if (d.kind === "free_shipping") {
    return "Free shipping"
  }
  return d.kind
}

export function formatDuration(d: Discount): string {
  if (d.duration === "once") return "Once"
  if (d.duration === "forever") return "Forever"
  const cycles = d.duration_cycles ?? 0
  return `Repeating (${cycles} ${cycles === 1 ? "cycle" : "cycles"})`
}

export function formatRedemptions(
  times: number,
  max: number | null,
  perCustomer: number | null
): string {
  const total = max !== null ? `${times} / ${max}` : `${times} / ∞`
  return perCustomer !== null ? `${total} (${perCustomer}/customer)` : total
}

export function parseRedemptionCaps(
  maxRedemptions: string,
  maxPerCustomer: string
):
  | { ok: true; maxRedemptions?: number; maxPerCustomer?: number }
  | { ok: false; error: string } {
  const maxTotal = parseOptionalPositiveInt(maxRedemptions)
  if (!maxTotal.ok) {
    return {
      ok: false,
      error: "Max redemptions must be a positive whole number.",
    }
  }
  const maxCustomer = parseOptionalPositiveInt(maxPerCustomer)
  if (!maxCustomer.ok) {
    return {
      ok: false,
      error: "Max redemptions per customer must be a positive whole number.",
    }
  }
  return {
    ok: true,
    maxRedemptions: maxTotal.value,
    maxPerCustomer: maxCustomer.value,
  }
}

export function validateUpdatedCapsAndExpiry({
  maxRedemptions,
  initialMax,
  maxPerCustomer,
  initialMaxPerCustomer,
  expiry,
  initialExpiry,
  expiryLabel,
}: {
  maxRedemptions: string
  initialMax: string
  maxPerCustomer: string
  initialMaxPerCustomer: string
  expiry: string
  initialExpiry: string
  expiryLabel: "redeem-by" | "expiration"
}):
  | {
      ok: true
      maxRedemptions?: number
      maxPerCustomer?: number
      expiryIso?: string
    }
  | { ok: false; error: string } {
  const maxChanged = maxRedemptions.trim() !== initialMax
  if (maxChanged && initialMax && !maxRedemptions.trim()) {
    return {
      ok: false,
      error:
        "Existing max redemptions cannot be cleared; enter a positive whole number.",
    }
  }
  const maxTotal = parseOptionalPositiveInt(maxRedemptions)
  if (!maxTotal.ok) {
    return {
      ok: false,
      error: "Max redemptions must be a positive whole number.",
    }
  }

  const maxCustomerChanged = maxPerCustomer.trim() !== initialMaxPerCustomer
  if (maxCustomerChanged && initialMaxPerCustomer && !maxPerCustomer.trim()) {
    return {
      ok: false,
      error:
        "Existing per-customer cap cannot be cleared; enter a positive whole number.",
    }
  }
  const maxCustomer = parseOptionalPositiveInt(maxPerCustomer)
  if (!maxCustomer.ok) {
    return {
      ok: false,
      error: "Max redemptions per customer must be a positive whole number.",
    }
  }

  const expiryChanged = expiry.trim() !== initialExpiry
  if (expiryChanged && initialExpiry && !expiry.trim()) {
    return {
      ok: false,
      error: `Existing ${expiryLabel} date cannot be cleared; keep or extend it.`,
    }
  }
  let expiryIso: string | undefined
  if (expiryChanged && expiry.trim()) {
    expiryIso = fromDatetimeLocal(expiry)
    if (!expiryIso) {
      return {
        ok: false,
        error: `Enter a valid ${expiryLabel} date and time.`,
      }
    }
  }

  return {
    ok: true,
    maxRedemptions: maxChanged ? maxTotal.value : undefined,
    maxPerCustomer: maxCustomerChanged ? maxCustomer.value : undefined,
    expiryIso,
  }
}
