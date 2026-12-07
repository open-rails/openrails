import { AdminMessage, useAdminUI } from "#orba/ui-context"
import { useAdminServices } from "#orba/context"
import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { Button } from "#orba/components/ui/button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "#orba/components/ui/dialog"
import { Input } from "#orba/components/ui/input"
import { Label } from "#orba/components/ui/label"
import { Textarea } from "#orba/components/ui/textarea"
import { useCatalogArea, useMerchantConfig } from "#orba/lib/capabilities"
import { DIALOG_WIDE } from "#orba/lib/dialog-width"
import { errorText } from "#orba/lib/error-text"
import {
  addDecimals,
  amountFromInput,
  compareDecimals,
  currencyScale,
  declaredUnits,
  formatScaledAmount,
  isNegativeDecimal,
  isPositiveDecimal,
  isZeroDecimal,
  parseAmount,
  subDecimals,
  type UnitScales,
} from "#orba/lib/format"
import type {
  CreateCreditNoteParams,
  CreditNote,
  CreditNoteLineParams,
  CreditNotePreview,
  Invoice,
} from "@openrails/billing-ui/wire"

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

function toEditableScaledAmount(
  amount: string | undefined,
  currency: string | undefined,
  scales: UnitScales
): string {
  if (!amount) return ""
  const scale = resolveCurrencyScale(currency, scales)
  if (scale === undefined) return amount
  return parseAmount(amount, scale) ?? amount
}

function parseScaledInput(
  major: string,
  currency: string | undefined,
  scales: UnitScales
): string | null {
  const scale = resolveCurrencyScale(currency, scales)
  if (scale !== undefined) return amountFromInput(major, scale)
  const trimmed = major.trim()
  return /^\d+(?:\.\d+)?$/.test(trimmed) ? trimmed : null
}

function isApplyToInvoiceEligible(invoice?: Invoice): boolean {
  return Boolean(
    invoice &&
      invoice.status === "open" &&
      invoice.origin !== "subscription" &&
      invoice.collection_owner === "engine" &&
      invoice.payment.status === "requires_payment_method"
  )
}

interface DraftLine {
  key: string
  type: "invoice_line_item" | "custom_line_item"
  invoiceLineId: string
  description: string
  amount: string
  taxAmount: string
}

let lineCounter = 0
function nextLineKey(): string {
  lineCounter += 1
  return `cn-line-${lineCounter}`
}

function computeInitialDraft(invoice: Invoice | undefined, scales: UnitScales) {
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

function sumDraftTotal(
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

export function IssueCreditNoteDialog({
  open,
  onOpenChange,
  invoice: fixedInvoice,
  onCreated,
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
  invoice?: Invoice
  onCreated?: (creditNote: CreditNote) => void
}) {
  const busyRef = React.useRef(false)
  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (!next && !busyRef.current) onOpenChange(false)
      }}
    >
      {open && (
        <IssueCreditNoteDialogContent
          key={fixedInvoice?.id ?? "manual"}
          fixedInvoice={fixedInvoice}
          busyRef={busyRef}
          onClose={() => onOpenChange(false)}
          onCreated={onCreated}
        />
      )}
    </Dialog>
  )
}

function IssueCreditNoteDialogContent({
  fixedInvoice,
  busyRef,
  onClose,
  onCreated,
}: {
  fixedInvoice?: Invoice
  busyRef: React.MutableRefObject<boolean>
  onClose: () => void
  onCreated?: (creditNote: CreditNote) => void
}) {
  const { invoiceQueries } = useAdminServices()
  const { id: adminId } = useAdminUI()
  const unitScales = useMerchantUnitScales()

  const [invoiceIdInput, setInvoiceIdInput] = React.useState(
    fixedInvoice?.id ?? ""
  )
  const resolvedInvoiceId = (fixedInvoice?.id ?? invoiceIdInput).trim()

  const fetchedInvoice = useQuery({
    ...invoiceQueries.detail(resolvedInvoiceId),
    enabled: !fixedInvoice && resolvedInvoiceId.length > 0,
  })
  const invoice = fixedInvoice ?? fetchedInvoice.data

  return (
    <DialogContent className={`${DIALOG_WIDE} max-h-[90vh] overflow-y-auto`}>
      <DialogHeader>
        <DialogTitle>
          <AdminMessage id="Issue credit note" />
        </DialogTitle>
        <DialogDescription>
          <AdminMessage id="Credit notes are immutable GAAP / VAT adjustments against a finalized invoice. Review the live server preview before issuing." />
        </DialogDescription>
      </DialogHeader>

      <div className="grid gap-1.5">
        <Label htmlFor={adminId("cn-invoice-id")}>
          <AdminMessage id="Invoice" />
        </Label>
        {fixedInvoice ? (
          <Input
            id={adminId("cn-invoice-id")}
            value={
              fixedInvoice.number != null
                ? `#${fixedInvoice.number} (${fixedInvoice.id})`
                : fixedInvoice.id
            }
            readOnly
            className="bg-muted font-mono text-xs"
          />
        ) : (
          <Input
            id={adminId("cn-invoice-id")}
            value={invoiceIdInput}
            onChange={(e) => setInvoiceIdInput(e.target.value)}
            placeholder="inv_..."
            required
          />
        )}
        {!fixedInvoice && fetchedInvoice.isFetching && (
          <p className="text-xs text-muted-foreground">
            <AdminMessage id="Loading invoice…" />
          </p>
        )}
        {!fixedInvoice && fetchedInvoice.error && resolvedInvoiceId && (
          <p className="text-xs text-destructive">
            {errorText(fetchedInvoice.error).text}
          </p>
        )}
      </div>

      <CreditNoteFormBody
        key={invoice?.id ?? "no-invoice"}
        invoice={invoice}
        invoiceId={resolvedInvoiceId}
        unitScales={unitScales}
        busyRef={busyRef}
        onClose={onClose}
        onCreated={onCreated}
      />
    </DialogContent>
  )
}

function CreditNoteFormBody({
  invoice,
  invoiceId,
  unitScales,
  busyRef,
  onClose,
  onCreated,
}: {
  invoice?: Invoice
  invoiceId: string
  unitScales: UnitScales
  busyRef: React.MutableRefObject<boolean>
  onClose: () => void
  onCreated?: (creditNote: CreditNote) => void
}) {
  const { adminMutations, previewCreditNote, toast } = useAdminServices()
  const { id: adminId, text } = useAdminUI()
  const queryClient = useQueryClient()
  const createMutation = useMutation(
    adminMutations.createCreditNote(queryClient)
  )

  const currency = invoice?.currency
  const canApplyToInvoice = isApplyToInvoiceEligible(invoice)
  const isMerchantUnit = Boolean(
    currency && currencyScale(currency) === undefined
  )

  const initialDraft = React.useMemo(
    () => computeInitialDraft(invoice, unitScales),
    [invoice, unitScales]
  )

  const [reason, setReason] = React.useState<CreditNoteReason>("billing_error")
  const [memo, setMemo] = React.useState("")
  const [lines, setLines] = React.useState<DraftLine[]>(
    () => initialDraft.lines
  )
  const [refundAmount, setRefundAmount] = React.useState(
    initialDraft.allocations.refund
  )
  const [creditAmount, setCreditAmount] = React.useState(
    initialDraft.allocations.credit
  )
  const [appliedAmount, setAppliedAmount] = React.useState(
    initialDraft.allocations.applied
  )
  const [outOfBandAmount, setOutOfBandAmount] = React.useState(
    initialDraft.allocations.outOfBand
  )
  const [creditExpiresAt, setCreditExpiresAt] = React.useState("")

  const [previewState, setPreviewState] = React.useState<{
    data: CreditNotePreview | null
    loading: boolean
    error: string | null
    payloadKey: string | null
  }>({ data: null, loading: false, error: null, payloadKey: null })
  const [submitError, setSubmitError] = React.useState<string | null>(null)

  const previewSeqRef = React.useRef(0)
  const previewAbortRef = React.useRef<AbortController | null>(null)
  const idempotencyRef = React.useRef<{ payload: string; key: string } | null>(
    null
  )

  React.useEffect(() => {
    return () => {
      previewAbortRef.current?.abort()
    }
  }, [])

  const buildPayload = React.useCallback(():
    | { ok: true; params: CreateCreditNoteParams }
    | { ok: false; message: string } => {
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
      ...(hasApplied ? { applied_to_invoice_amount: applied.value } : {}),
      ...(hasOob ? { out_of_band_amount: oob.value } : {}),
      ...(expiresIso ? { credit_expires_at: expiresIso } : {}),
    }

    return { ok: true, params }
  }, [
    invoiceId,
    lines,
    currency,
    unitScales,
    isMerchantUnit,
    refundAmount,
    creditAmount,
    canApplyToInvoice,
    appliedAmount,
    outOfBandAmount,
    creditExpiresAt,
    reason,
    memo,
  ])

  const fetchPreview = React.useCallback(async () => {
    previewAbortRef.current?.abort()
    const built = buildPayload()
    if (!built.ok) {
      previewSeqRef.current += 1
      setPreviewState({
        data: null,
        loading: false,
        error: null,
        payloadKey: null,
      })
      return
    }

    const controller = new AbortController()
    previewAbortRef.current = controller
    const seq = ++previewSeqRef.current
    const payloadKey = JSON.stringify(built.params)

    setPreviewState((prev) => ({ ...prev, loading: true, error: null }))
    try {
      const res = await previewCreditNote(built.params, controller.signal)
      if (!controller.signal.aborted && seq === previewSeqRef.current) {
        setPreviewState({
          data: res,
          loading: false,
          error: null,
          payloadKey,
        })
      }
    } catch (err) {
      if (!controller.signal.aborted && seq === previewSeqRef.current) {
        setPreviewState({
          data: null,
          loading: false,
          error: errorText(err).text,
          payloadKey: null,
        })
      }
    }
  }, [buildPayload, previewCreditNote])

  React.useEffect(() => {
    if (!invoiceId) return
    const timer = window.setTimeout(() => {
      void fetchPreview()
    }, 300)
    return () => {
      window.clearTimeout(timer)
      previewAbortRef.current?.abort()
    }
  }, [invoiceId, fetchPreview])

  const builtNow = buildPayload()
  const currentPayloadKey = builtNow.ok ? JSON.stringify(builtNow.params) : null
  const preview = previewState.data
  const previewLoading = previewState.loading
  const previewError = previewState.error
  const previewIsCurrent = Boolean(
    preview && currentPayloadKey && previewState.payloadKey === currentPayloadKey
  )
  const draftLineTotal = sumDraftTotal(lines, currency, unitScales)

  const refundExhausted = Boolean(
    preview && isZeroDecimal(preview.refundable_remaining)
  )
  const canCashRefund = !isMerchantUnit && !refundExhausted

  const assignAllTo = (
    bucket: "refund" | "credit" | "applied" | "out_of_band"
  ) => {
    const target =
      preview?.total ??
      draftLineTotal ??
      (invoice
        ? toEditableScaledAmount(
            canApplyToInvoice && invoice.amount_due
              ? invoice.amount_due
              : invoice.total,
            invoice.currency,
            unitScales
          )
        : "")
    setRefundAmount(bucket === "refund" ? target : "")
    setCreditAmount(bucket === "credit" ? target : "")
    setAppliedAmount(bucket === "applied" ? target : "")
    setOutOfBandAmount(bucket === "out_of_band" ? target : "")
    if (bucket !== "credit") setCreditExpiresAt("")
  }

  const updateLine = (key: string, patch: Partial<DraftLine>) => {
    setLines((prev) =>
      prev.map((l) => (l.key === key ? { ...l, ...patch } : l))
    )
  }

  const addLine = () => {
    setLines((prev) => [
      ...prev,
      {
        key: nextLineKey(),
        type: "custom_line_item",
        invoiceLineId: "",
        description: "",
        amount: "",
        taxAmount: "",
      },
    ])
  }

  const removeLine = (key: string) => {
    setLines((prev) =>
      prev.length > 1 ? prev.filter((l) => l.key !== key) : prev
    )
  }

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (busyRef.current || createMutation.isPending) return
    setSubmitError(null)

    const built = buildPayload()
    if (!built.ok) {
      setSubmitError(built.message)
      return
    }

    const serialized = JSON.stringify(built.params)
    if (previewState.payloadKey !== serialized) {
      setSubmitError("Wait for the live preview to refresh before issuing.")
      return
    }

    if (
      !idempotencyRef.current ||
      idempotencyRef.current.payload !== serialized
    ) {
      idempotencyRef.current = {
        payload: serialized,
        key: crypto.randomUUID(),
      }
    }

    busyRef.current = true
    try {
      const created = await createMutation.mutateAsync({
        body: built.params,
        idempotencyKey: idempotencyRef.current.key,
      })
      idempotencyRef.current = null
      toast.success(`Credit note ${created.number} issued`)
      onCreated?.(created)
      onClose()
    } catch (err) {
      setSubmitError(errorText(err).text)
    } finally {
      busyRef.current = false
    }
  }

  const displayCurrency = preview?.currency ?? currency ?? "USD"
  const fmtMoney = (amt: string, cur: string) =>
    formatScaledAmount(amt, cur, unitScales)

  return (
    <form onSubmit={handleSubmit} className="grid gap-4">
      <div className="grid gap-1.5">
        <Label htmlFor={adminId("cn-reason")}>
          <AdminMessage id="Reason" />
        </Label>
        <select
          id={adminId("cn-reason")}
          className="h-9 max-w-xs rounded-md border bg-background px-2 text-sm"
          value={reason}
          onChange={(e) => setReason(e.target.value as CreditNoteReason)}
        >
          {CREDIT_NOTE_REASONS.map((r) => (
            <option key={r.value} value={r.value}>
              {text(r.label)}
            </option>
          ))}
        </select>
      </div>

      <div className="grid gap-2">
        <div className="flex items-center justify-between">
          <Label>
            <AdminMessage id="Lines" />
          </Label>
          <Button type="button" size="sm" variant="outline" onClick={addLine}>
            <AdminMessage id="Add line" />
          </Button>
        </div>
        <div className="grid gap-3">
          {lines.map((line, index) => (
            <div key={line.key} className="grid gap-2 rounded-md border p-3">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div className="flex flex-wrap items-center gap-2">
                  <select
                    aria-label={`${text("Line")} ${index + 1} ${text("Type")}`}
                    className="h-8 rounded-md border bg-background px-2 text-xs"
                    value={line.type}
                    onChange={(e) => {
                      const nextType = e.target.value as DraftLine["type"]
                      const firstLine = invoice?.lines[0]
                      const firstNet = firstLine
                        ? subDecimals(
                            firstLine.amount,
                            firstLine.discount_amount ?? "0"
                          ) ?? firstLine.amount
                        : undefined
                      updateLine(line.key, {
                        type: nextType,
                        invoiceLineId:
                          nextType === "invoice_line_item"
                            ? firstLine?.id ?? ""
                            : "",
                        description:
                          nextType === "invoice_line_item" && firstLine
                            ? firstLine.description
                            : line.description,
                        amount:
                          nextType === "invoice_line_item" &&
                          firstNet &&
                          invoice
                            ? toEditableScaledAmount(
                                firstNet,
                                invoice.currency,
                                unitScales
                              )
                            : line.amount,
                      })
                    }}
                  >
                    <option value="invoice_line_item">
                      {text("Invoice line item")}
                    </option>
                    <option value="custom_line_item">
                      {text("Custom line item")}
                    </option>
                  </select>

                  {line.type === "invoice_line_item" &&
                  invoice &&
                  invoice.lines.length > 0 ? (
                    <select
                      aria-label={`${text("Line")} ${index + 1} ${text("Invoice line")}`}
                      className="h-8 max-w-xs rounded-md border bg-background px-2 text-xs"
                      value={line.invoiceLineId}
                      onChange={(e) => {
                        const picked = invoice.lines.find(
                          (il) => il.id === e.target.value
                        )
                        const pickedNet = picked
                          ? subDecimals(
                              picked.amount,
                              picked.discount_amount ?? "0"
                            ) ?? picked.amount
                          : undefined
                        updateLine(line.key, {
                          invoiceLineId: e.target.value,
                          description: picked?.description ?? "",
                          amount: pickedNet
                            ? toEditableScaledAmount(
                                pickedNet,
                                invoice.currency,
                                unitScales
                              )
                            : line.amount,
                        })
                      }}
                    >
                      <option value="">{text("Choose invoice line…")}</option>
                      {invoice.lines.map((il) => {
                        const net =
                          subDecimals(il.amount, il.discount_amount ?? "0") ??
                          il.amount
                        return (
                          <option key={il.id} value={il.id}>
                            {il.description} ({fmtMoney(net, invoice.currency)})
                          </option>
                        )
                      })}
                    </select>
                  ) : line.type === "invoice_line_item" ? (
                    <Input
                      aria-label={`${text("Line")} ${index + 1} ${text("Invoice line ID")}`}
                      className="h-8 w-48 font-mono text-xs"
                      value={line.invoiceLineId}
                      onChange={(e) =>
                        updateLine(line.key, {
                          invoiceLineId: e.target.value,
                        })
                      }
                      placeholder="il_..."
                    />
                  ) : null}
                </div>
                {lines.length > 1 && (
                  <Button
                    type="button"
                    size="sm"
                    variant="ghost"
                    onClick={() => removeLine(line.key)}
                  >
                    <AdminMessage id="Remove" />
                  </Button>
                )}
              </div>

              <div className="grid gap-2 sm:grid-cols-[1fr_8rem_8rem]">
                <Input
                  aria-label={`${text("Line")} ${index + 1} ${text("Description")}`}
                  value={line.description}
                  onChange={(e) =>
                    updateLine(line.key, { description: e.target.value })
                  }
                  placeholder={text("Line description")}
                />
                <Input
                  aria-label={`${text("Line")} ${index + 1} ${text("Amount")}`}
                  inputMode="decimal"
                  value={line.amount}
                  onChange={(e) =>
                    updateLine(line.key, { amount: e.target.value })
                  }
                  placeholder={`${text("Amount")} (${displayCurrency})`}
                />
                <Input
                  aria-label={`${text("Line")} ${index + 1} ${text("Tax")}`}
                  inputMode="decimal"
                  value={line.taxAmount}
                  onChange={(e) =>
                    updateLine(line.key, { taxAmount: e.target.value })
                  }
                  placeholder={text("Tax (opt.)")}
                />
              </div>
            </div>
          ))}
        </div>
      </div>

      <div className="grid gap-2">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <Label>
            <AdminMessage id="Allocations" />
          </Label>
          <div className="flex flex-wrap gap-1">
            <Button
              type="button"
              size="sm"
              variant="ghost"
              disabled={!canCashRefund}
              title={
                isMerchantUnit
                  ? text("Cash refunds are unavailable for merchant unit invoices.")
                  : refundExhausted
                    ? text("No refundable payment balance remains on this invoice.")
                    : undefined
              }
              onClick={() => assignAllTo("refund")}
            >
              <AdminMessage id="All to refund" />
            </Button>
            <Button
              type="button"
              size="sm"
              variant="ghost"
              onClick={() => assignAllTo("credit")}
            >
              <AdminMessage id="All to wallet credit" />
            </Button>
            {canApplyToInvoice && (
              <Button
                type="button"
                size="sm"
                variant="ghost"
                onClick={() => assignAllTo("applied")}
              >
                <AdminMessage id="All to open invoice" />
              </Button>
            )}
            <Button
              type="button"
              size="sm"
              variant="ghost"
              onClick={() => assignAllTo("out_of_band")}
            >
              <AdminMessage id="All out of band" />
            </Button>
          </div>
        </div>
        <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
          <div className="grid gap-1">
            <Label htmlFor={adminId("cn-refund-amount")} className="text-xs">
              <AdminMessage id="Cash refund" />
            </Label>
            <Input
              id={adminId("cn-refund-amount")}
              inputMode="decimal"
              value={isMerchantUnit ? "" : refundAmount}
              disabled={!canCashRefund}
              onChange={(e) => setRefundAmount(e.target.value)}
              placeholder="0.00"
            />
          </div>
          <div className="grid gap-1">
            <Label htmlFor={adminId("cn-credit-amount")} className="text-xs">
              <AdminMessage id="Wallet credit" />
            </Label>
            <Input
              id={adminId("cn-credit-amount")}
              inputMode="decimal"
              value={creditAmount}
              onChange={(e) => setCreditAmount(e.target.value)}
              placeholder="0.00"
            />
          </div>
          <div className="grid gap-1">
            <Label htmlFor={adminId("cn-applied-amount")} className="text-xs">
              <AdminMessage id="Apply to invoice" />
            </Label>
            <Input
              id={adminId("cn-applied-amount")}
              inputMode="decimal"
              value={canApplyToInvoice ? appliedAmount : ""}
              disabled={!canApplyToInvoice}
              title={
                !canApplyToInvoice
                  ? text(
                      "Available only for open, engine-collected non-subscription invoices without a payment in progress."
                    )
                  : undefined
              }
              onChange={(e) => setAppliedAmount(e.target.value)}
              placeholder="0.00"
            />
          </div>
          <div className="grid gap-1">
            <Label htmlFor={adminId("cn-oob-amount")} className="text-xs">
              <AdminMessage id="Out of band" />
            </Label>
            <Input
              id={adminId("cn-oob-amount")}
              inputMode="decimal"
              value={outOfBandAmount}
              onChange={(e) => setOutOfBandAmount(e.target.value)}
              placeholder="0.00"
            />
          </div>
        </div>
        {creditAmount.trim() && !isZeroDecimal(creditAmount.trim()) && (
          <div className="grid max-w-xs gap-1">
            <Label htmlFor={adminId("cn-credit-expires")} className="text-xs">
              <AdminMessage id="Wallet credit expires (optional)" />
            </Label>
            <Input
              id={adminId("cn-credit-expires")}
              type="datetime-local"
              value={creditExpiresAt}
              onChange={(e) => setCreditExpiresAt(e.target.value)}
            />
          </div>
        )}
      </div>

      <div className="grid gap-1.5">
        <Label htmlFor={adminId("cn-memo")}>
          <AdminMessage id="Memo (optional)" />
        </Label>
        <Textarea
          id={adminId("cn-memo")}
          value={memo}
          onChange={(e) => setMemo(e.target.value)}
          rows={2}
          placeholder={text("Customer-visible note or accounting reference")}
        />
      </div>

      <div
        className="rounded-md border bg-muted/30 p-3 text-sm"
        data-testid="credit-note-preview"
      >
        <div className="mb-2 flex items-center justify-between gap-2">
          <span className="font-medium">
            <AdminMessage id="Live preview" />
          </span>
          <Button
            type="button"
            size="sm"
            variant="ghost"
            disabled={previewLoading}
            onClick={() => void fetchPreview()}
          >
            {previewLoading ? text("Calculating…") : text("Refresh preview")}
          </Button>
        </div>
        {previewError ? (
          <p role="alert" className="text-xs text-destructive">
            {previewError}
          </p>
        ) : preview ? (
          <div className="grid gap-2">
            <dl className="grid grid-cols-2 gap-x-4 gap-y-1 text-xs sm:grid-cols-3">
              <div>
                <dt className="text-muted-foreground">
                  <AdminMessage id="Remaining creditable" />
                </dt>
                <dd className="font-medium tabular-nums">
                  {fmtMoney(preview.remaining_creditable, preview.currency)}
                </dd>
              </div>
              <div>
                <dt className="text-muted-foreground">
                  <AdminMessage id="Refundable remaining" />
                </dt>
                <dd className="font-medium tabular-nums">
                  {fmtMoney(preview.refundable_remaining, preview.currency)}
                </dd>
              </div>
              <div>
                <dt className="text-muted-foreground">
                  <AdminMessage id="Invoice amount due" />
                </dt>
                <dd className="font-medium tabular-nums">
                  {fmtMoney(preview.invoice_amount_due, preview.currency)}
                </dd>
              </div>
            </dl>
            <dl className="grid grid-cols-2 gap-x-4 gap-y-1 border-t pt-2 text-xs sm:grid-cols-4">
              <div>
                <dt className="text-muted-foreground">
                  <AdminMessage id="Subtotal" />
                </dt>
                <dd className="font-medium tabular-nums">
                  {fmtMoney(preview.subtotal, preview.currency)}
                </dd>
              </div>
              <div>
                <dt className="text-muted-foreground">
                  <AdminMessage id="Exclusive tax" />
                </dt>
                <dd className="font-medium tabular-nums">
                  {fmtMoney(preview.tax_amount, preview.currency)}
                </dd>
              </div>
              <div>
                <dt className="text-muted-foreground">
                  <AdminMessage id="Inclusive tax" />
                </dt>
                <dd className="font-medium tabular-nums">
                  {fmtMoney(preview.tax_inclusive_amount, preview.currency)}
                </dd>
              </div>
              <div>
                <dt className="text-muted-foreground">
                  <AdminMessage id="Credit note total" />
                </dt>
                <dd className="text-sm font-semibold tabular-nums">
                  {fmtMoney(preview.total, preview.currency)}
                </dd>
              </div>
            </dl>
          </div>
        ) : (
          <p className="text-xs text-muted-foreground">
            <AdminMessage id="Enter lines and allocations to preview remaining ceilings and tax reversal." />
          </p>
        )}
      </div>

      {submitError && (
        <p role="alert" className="text-sm text-destructive">
          {submitError}
        </p>
      )}

      <DialogFooter>
        <Button
          type="button"
          variant="outline"
          disabled={createMutation.isPending}
          onClick={onClose}
        >
          <AdminMessage id="Cancel" />
        </Button>
        <Button
          type="submit"
          disabled={
            createMutation.isPending ||
            previewLoading ||
            Boolean(previewError) ||
            !previewIsCurrent
          }
        >
          {createMutation.isPending
            ? text("Issuing…")
            : text("Issue credit note")}
        </Button>
      </DialogFooter>
    </form>
  )
}
