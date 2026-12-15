import * as React from "react"
import { useQuery } from "@tanstack/react-query"

import { useAdminServices } from "#orba/context"
import { useCatalogArea, useMerchantConfig } from "#orba/lib/capabilities"
import {
  addDecimals,
  amountFromInput,
  compareDecimals,
  currencyScale,
  declaredUnits,
  isNegativeDecimal,
  isPositiveDecimal,
  isZeroDecimal,
  parseAmount,
  subDecimals,
  type UnitScales,
} from "#orba/lib/format"
import type {
  CreateCreditNoteParams,
  CreditNoteLineParams,
  Invoice,
} from "#orck/wire"

export type CreditNoteReason = NonNullable<CreateCreditNoteParams["reason"]>

export const CREDIT_NOTE_REASONS: {
  value: CreditNoteReason
  label: string
}[] = [
  { value: "billing_error", label: "Billing error" },
  { value: "order_change", label: "Order change" },
  { value: "product_unsatisfactory", label: "Product unsatisfactory" },
  { value: "duplicate", label: "Duplicate" },
  { value: "fraudulent", label: "Fraudulent" },
  { value: "goodwill", label: "Goodwill" },
  { value: "other", label: "Other" },
]

export function creditNoteReasonLabel(reason: string): string {
  return (
    CREDIT_NOTE_REASONS.find((r) => r.value === reason)?.label ??
    reason.replaceAll("_", " ")
  )
}

// useMerchantUnitScales loads the merchant's declared unit scales when the
// caller has catalog or merchant_config read access, so merchant-unit invoices
// and credit notes format and validate at their declared precision.
export function useMerchantUnitScales(): UnitScales {
  const { adminQueries } = useAdminServices()
  const catalog = useCatalogArea()
  const config = useMerchantConfig()
  const fromCatalog = useQuery({
    ...adminQueries.units(),
    enabled: catalog,
    retry: false,
  }).data
  const fromConfig = useQuery({
    ...adminQueries.merchantConfiguration(),
    enabled: !catalog && config,
    retry: false,
  }).data?.pricing_units
  const units = catalog ? fromCatalog : fromConfig
  return React.useMemo(() => declaredUnits(units), [units])
}

function resolveCurrencyScale(
  currency: string | undefined,
  scales: UnitScales
): number | undefined {
  if (!currency) return undefined
  const code = currency.trim().toUpperCase()
  return scales[code] ?? currencyScale(code)
}

export function toEditableScaledAmount(
  amount: string | undefined,
  currency: string | undefined,
  scales: UnitScales
): string {
  if (!amount) return ""
  const scale = resolveCurrencyScale(currency, scales)
  if (scale === undefined) return amount
  return parseAmount(amount, scale) ?? amount
}

export function parseScaledInput(
  major: string,
  currency: string | undefined,
  scales: UnitScales
): string | null {
  const scale = resolveCurrencyScale(currency, scales)
  if (scale !== undefined) return amountFromInput(major, scale)
  const trimmed = major.trim()
  return /^\d+(?:\.\d+)?$/.test(trimmed) ? trimmed : null
}

export function isApplyToInvoiceEligible(invoice?: Invoice): boolean {
  return Boolean(
    invoice &&
    invoice.status === "open" &&
    invoice.origin !== "subscription" &&
    invoice.collection_owner === "engine" &&
    invoice.payment.status === "requires_payment_method"
  )
}

export function applyToInvoiceDisabledReason(
  invoice?: Invoice
): string | undefined {
  if (!invoice || isApplyToInvoiceEligible(invoice)) return undefined
  if (invoice.status !== "open") {
    return "Apply to invoice is only available for open invoices."
  }
  if (invoice.collection_owner === "nmi_schedule") {
    return "Apply to invoice is unavailable on open NMI-scheduled invoices because NMI owns the billing schedule."
  }
  if (invoice.collection_owner !== "engine") {
    return "Apply to invoice is unavailable on provider-collected invoices."
  }
  if (invoice.origin === "subscription") {
    return "Apply to invoice is unavailable on subscription invoices."
  }
  return "Apply to invoice is unavailable while a payment is in progress."
}

export interface DraftLine {
  key: string
  type: "invoice_line_item" | "custom_line_item"
  invoiceLineId: string
  description: string
  amount: string
  taxAmount: string
}

let lineCounter = 0
export function nextLineKey(): string {
  lineCounter += 1
  return `cn-line-${lineCounter}`
}

export function computeInitialDraft(
  invoice: Invoice | undefined,
  scales: UnitScales
) {
  const canApply = isApplyToInvoiceEligible(invoice)
  if (!invoice) {
    return {
      lines: [
        {
          key: nextLineKey(),
          type: "custom_line_item" as const,
          invoiceLineId: "",
          description: "",
          amount: "",
          taxAmount: "",
        },
      ],
      allocations: { refund: "", credit: "", applied: "", outOfBand: "" },
    }
  }

  let lines: DraftLine[]
  let initialGrossTotal: string

  if (invoice.lines.length > 0) {
    const first = invoice.lines[0]
    const netAmount =
      subDecimals(first.amount, first.discount_amount ?? "0") ?? first.amount
    const lineExclusiveTax = first.tax_amount ?? "0"
    const lineGross = addDecimals(netAmount, lineExclusiveTax) ?? netAmount

    if (
      canApply &&
      invoice.amount_due &&
      isPositiveDecimal(invoice.amount_due) &&
      compareDecimals(lineGross, invoice.amount_due) > 0
    ) {
      const capped = toEditableScaledAmount(
        invoice.amount_due,
        invoice.currency,
        scales
      )
      lines = [
        {
          key: nextLineKey(),
          type: "invoice_line_item",
          invoiceLineId: first.id,
          description: first.description,
          amount: capped,
          taxAmount: "0",
        },
      ]
      initialGrossTotal = capped
    } else {
      lines = [
        {
          key: nextLineKey(),
          type: "invoice_line_item",
          invoiceLineId: first.id,
          description: first.description,
          amount: toEditableScaledAmount(netAmount, invoice.currency, scales),
          taxAmount: "",
        },
      ]
      initialGrossTotal = toEditableScaledAmount(
        lineGross,
        invoice.currency,
        scales
      )
    }
  } else {
    const base =
      canApply && invoice.amount_due ? invoice.amount_due : invoice.total
    const editable = toEditableScaledAmount(base, invoice.currency, scales)
    lines = [
      {
        key: nextLineKey(),
        type: "custom_line_item",
        invoiceLineId: "",
        description: "",
        amount: editable,
        taxAmount: "",
      },
    ]
    initialGrossTotal = editable
  }

  const isMerchantUnit = currencyScale(invoice.currency) === undefined
  const allocations =
    invoice.status === "paid" && !isMerchantUnit
      ? { refund: initialGrossTotal, credit: "", applied: "", outOfBand: "" }
      : canApply
        ? { refund: "", credit: "", applied: initialGrossTotal, outOfBand: "" }
        : { refund: "", credit: "", applied: "", outOfBand: initialGrossTotal }

  return { lines, allocations }
}

function fromDatetimeLocal(value: string): string | undefined {
  const trimmed = value.trim()
  if (!trimmed) return undefined
  const d = new Date(trimmed)
  return Number.isNaN(d.getTime()) ? undefined : d.toISOString()
}

export function sumDraftTotal(
  lines: DraftLine[],
  currency: string | undefined,
  scales: UnitScales
): string | null {
  if (!currency) return null
  let sum = "0"
  for (const line of lines) {
    if (line.amount.trim()) {
      const a = parseScaledInput(line.amount, currency, scales)
      if (!a) return null
      const next = addDecimals(sum, a)
      if (!next) return null
      sum = next
    }
    if (line.taxAmount.trim()) {
      const t = parseScaledInput(line.taxAmount, currency, scales)
      if (!t) return null
      const next = addDecimals(sum, t)
      if (!next) return null
      sum = next
    }
  }
  return sum
}

export function buildCreditNotePayload(input: {
  invoiceId: string
  lines: DraftLine[]
  currency: string | undefined
  unitScales: UnitScales
  isMerchantUnit: boolean
  canApplyToInvoice: boolean
  refundAmount: string
  creditAmount: string
  appliedAmount: string
  outOfBandAmount: string
  creditExpiresAt: string
  returnPrepaidCredit?: boolean
  reason: CreditNoteReason
  memo: string
}):
  | { ok: true; params: CreateCreditNoteParams }
  | { ok: false; message: string } {
  const {
    invoiceId,
    lines,
    currency,
    unitScales,
    isMerchantUnit,
    canApplyToInvoice,
    refundAmount,
    creditAmount,
    appliedAmount,
    outOfBandAmount,
    creditExpiresAt,
    returnPrepaidCredit,
    reason,
    memo,
  } = input

  if (!invoiceId) {
    return { ok: false, message: "Enter an invoice ID." }
  }
  if (lines.length === 0) {
    return { ok: false, message: "Add at least one credit line." }
  }

  const parseAmountField = (
    raw: string,
    label: string
  ): { ok: true; value?: string } | { ok: false; message: string } => {
    const trimmed = raw.trim()
    if (!trimmed) return { ok: true, value: undefined }
    const parsed = parseScaledInput(trimmed, currency, unitScales)
    if (parsed === null || isNegativeDecimal(parsed)) {
      return {
        ok: false,
        message: currency
          ? `${label} must be a non-negative ${currency} amount.`
          : `${label} must be a non-negative decimal.`,
      }
    }
    return { ok: true, value: parsed }
  }

  const wireLines: CreditNoteLineParams[] = []
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i]
    const idx = i + 1
    if (line.type === "invoice_line_item") {
      if (!line.invoiceLineId.trim()) {
        return {
          ok: false,
          message: `Line ${idx}: select an invoice line item.`,
        }
      }
    } else if (!line.description.trim()) {
      return {
        ok: false,
        message: `Line ${idx}: enter a description for custom line item.`,
      }
    }

    const amt = parseAmountField(line.amount, `Line ${idx} amount`)
    if (!amt.ok) return amt
    if (line.type === "custom_line_item" && !amt.value) {
      return {
        ok: false,
        message: `Line ${idx}: enter an amount for custom line item.`,
      }
    }
    if (amt.value && !isPositiveDecimal(amt.value)) {
      return {
        ok: false,
        message: `Line ${idx}: amount must be greater than zero.`,
      }
    }

    const tax = parseAmountField(line.taxAmount, `Line ${idx} tax`)
    if (!tax.ok) return tax

    wireLines.push({
      type: line.type,
      ...(line.type === "invoice_line_item"
        ? { invoice_line_id: line.invoiceLineId.trim() }
        : {}),
      ...(line.description.trim()
        ? { description: line.description.trim() }
        : {}),
      ...(amt.value ? { amount: amt.value } : {}),
      // Preserve explicit "0" overrides so callers can suppress auto-reversed tax.
      ...(tax.value !== undefined ? { tax_amount: tax.value } : {}),
    })
  }

  const refund = isMerchantUnit
    ? ({ ok: true, value: undefined } as const)
    : parseAmountField(refundAmount, "Refund amount")
  if (!refund.ok) return refund
  const credit = parseAmountField(creditAmount, "Wallet credit amount")
  if (!credit.ok) return credit
  const applied = canApplyToInvoice
    ? parseAmountField(appliedAmount, "Applied to invoice amount")
    : ({ ok: true, value: undefined } as const)
  if (!applied.ok) return applied
  const oob = parseAmountField(outOfBandAmount, "Out of band amount")
  if (!oob.ok) return oob

  const hasRefund = Boolean(refund.value && !isZeroDecimal(refund.value))
  const hasCredit = Boolean(credit.value && !isZeroDecimal(credit.value))
  const hasApplied = Boolean(applied.value && !isZeroDecimal(applied.value))
  const hasOob = Boolean(oob.value && !isZeroDecimal(oob.value))

  if (!hasRefund && !hasCredit && !hasApplied && !hasOob) {
    return {
      ok: false,
      message: "Allocate the credit note total across one or more buckets.",
    }
  }

  let expiresIso: string | undefined
  if (hasCredit && creditExpiresAt.trim()) {
    expiresIso = fromDatetimeLocal(creditExpiresAt)
    if (!expiresIso) {
      return { ok: false, message: "Enter a valid credit expiration date." }
    }
  }

  const params: CreateCreditNoteParams = {
    invoice_id: invoiceId,
    reason,
    ...(memo.trim() ? { memo: memo.trim() } : {}),
    lines: wireLines,
    ...(hasRefund ? { refund_amount: refund.value } : {}),
    ...(hasCredit ? { credit_amount: credit.value } : {}),
    ...(returnPrepaidCredit ? { return_prepaid_credit: true } : {}),
    ...(hasApplied ? { applied_to_invoice_amount: applied.value } : {}),
    ...(hasOob ? { out_of_band_amount: oob.value } : {}),
    ...(expiresIso ? { credit_expires_at: expiresIso } : {}),
  }

  return { ok: true, params }
}
