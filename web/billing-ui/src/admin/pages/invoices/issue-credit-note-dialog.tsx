import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { FormField } from "#orba/components/form-field"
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
import { Textarea } from "#orba/components/ui/textarea"
import { useAdminServices } from "#orba/context"
import { useMerchantConfig } from "#orba/lib/capabilities"
import { DIALOG_WIDE } from "#orba/lib/dialog-width"
import { errorText } from "#orba/lib/error-text"
import {
  currencyScale,
  formatDate,
  formatScaledAmount,
  isZeroDecimal,
  subDecimals,
  type UnitScales,
} from "#orba/lib/format"
import { useAdminUI } from "#orba/ui-context"
import type { CreditNote, CreditNotePreview, Invoice } from "#orck/wire"

import {
  applyToInvoiceDisabledReason,
  buildCreditNotePayload,
  computeInitialDraft,
  CREDIT_NOTE_REASONS,
  isApplyToInvoiceEligible,
  nextLineKey,
  sumDraftTotal,
  toEditableScaledAmount,
  useMerchantUnitScales,
  type CreditNoteReason,
  type DraftLine,
} from "./credit-note-model"
import {
  CreditNoteAllocationsSection,
  CreditNoteLinesSection,
  CreditNotePreviewCard,
} from "./credit-note-sections"

export {
  CREDIT_NOTE_REASONS,
  creditNoteReasonLabel,
  useMerchantUnitScales,
  type CreditNoteReason,
} from "./credit-note-model"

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
        <DialogTitle>Issue credit note</DialogTitle>
        <DialogDescription>
          Credit notes are immutable GAAP / VAT adjustments against a finalized
          invoice. Review the live server preview before issuing.
        </DialogDescription>
      </DialogHeader>

      <FormField label="Invoice" id="cn-invoice-id">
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
            placeholder="in_..."
            required
          />
        )}
        {!fixedInvoice && fetchedInvoice.isFetching && (
          <p className="text-xs text-muted-foreground">Loading invoice…</p>
        )}
        {!fixedInvoice && fetchedInvoice.error && resolvedInvoiceId && (
          <p className="text-xs text-destructive">
            {errorText(fetchedInvoice.error).text}
          </p>
        )}
      </FormField>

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
  const { adminMutations, adminQueries, previewCreditNote, toast } =
    useAdminServices()
  const { id: adminId } = useAdminUI()
  const canReadConfig = useMerchantConfig()
  const queryClient = useQueryClient()
  const createMutation = useMutation(
    adminMutations.createCreditNote(queryClient)
  )
  const { data: controls } = useQuery({
    ...adminQueries.merchantControls(),
    enabled: canReadConfig,
  })

  const currency = invoice?.currency
  const canApplyToInvoice = isApplyToInvoiceEligible(invoice)
  const applyDisabledReason = applyToInvoiceDisabledReason(invoice)
  const isMerchantUnit = Boolean(
    currency && currencyScale(currency) === undefined
  )
  const membershipLine = invoice?.lines.length === 1 ? invoice.lines[0] : null
  const canReturnPrepaidCredit =
    invoice?.status === "paid" &&
    Boolean(invoice.payment.payment_id) &&
    !isMerchantUnit &&
    !isZeroDecimal(invoice.credited_amount) &&
    (invoice.origin === "checkout" ||
      (invoice.renewal != null && invoice.collection_owner === "engine")) &&
    Boolean(
      membershipLine?.billing_interval_hours ||
        membershipLine?.billing_interval_months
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
  const [returnPrepaidCredit, setReturnPrepaidCredit] = React.useState(false)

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

  const buildPayload = React.useCallback(
    () =>
      buildCreditNotePayload({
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
      }),
    [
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
    ]
  )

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
    preview &&
    currentPayloadKey &&
    previewState.payloadKey === currentPayloadKey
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
    setReturnPrepaidCredit(false)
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
      <FormField label="Reason" id="cn-reason">
        <select
          id={adminId("cn-reason")}
          className="h-9 max-w-xs rounded-md border bg-background px-2 text-sm"
          value={reason}
          onChange={(e) => setReason(e.target.value as CreditNoteReason)}
        >
          {CREDIT_NOTE_REASONS.map((r) => (
            <option key={r.value} value={r.value}>
              {r.label}
            </option>
          ))}
        </select>
      </FormField>

      <CreditNoteLinesSection
        lines={lines}
        invoice={invoice}
        unitScales={unitScales}
        displayCurrency={displayCurrency}
        fmtMoney={fmtMoney}
        onAddLine={addLine}
        onUpdateLine={updateLine}
        onRemoveLine={removeLine}
      />

      {canReturnPrepaidCredit && invoice && (
        <div className="grid gap-1">
          <label className="flex items-center gap-2 text-sm">
            <input
              type="checkbox"
              checked={returnPrepaidCredit}
              aria-describedby={adminId("cn-return-prepaid-help")}
              onChange={(e) => {
                setReturnPrepaidCredit(e.target.checked)
                if (e.target.checked) {
                  const cardShare = subDecimals(invoice.total, invoice.credited_amount)
                  if (cardShare && canCashRefund) {
                    setRefundAmount(
                      toEditableScaledAmount(cardShare, invoice.currency, unitScales)
                    )
                  }
                  setCreditAmount(
                    toEditableScaledAmount(
                      invoice.credited_amount,
                      invoice.currency,
                      unitScales
                    )
                  )
                  setOutOfBandAmount("")
                  setCreditExpiresAt("")
                }
              }}
            />
            Return {fmtMoney(invoice.credited_amount, invoice.currency)} in
            original prepaid credit
          </label>
          <p id={adminId("cn-return-prepaid-help")} className="text-xs text-muted-foreground">
            {invoice.renewal
              ? `Period ${formatDate(invoice.renewal.period_starts_at)} to ${formatDate(invoice.renewal.period_ends_at)}. `
              : `${membershipLine?.description ?? "Membership"} on this invoice. `}
            Credit keeps its original expiry. Adjust the cash refund for any
            money already returned. By default, access ends once both shares
            are returned. Renewal stays scheduled.
          </p>
        </div>
      )}
      <CreditNoteAllocationsSection
        isMerchantUnit={isMerchantUnit}
        refundExhausted={refundExhausted}
        canCashRefund={canCashRefund}
        canApplyToInvoice={canApplyToInvoice}
        applyDisabledReason={applyDisabledReason}
        refundAmount={refundAmount}
        creditAmount={creditAmount}
        appliedAmount={appliedAmount}
        outOfBandAmount={outOfBandAmount}
        creditExpiresAt={creditExpiresAt}
        returnPrepaidCredit={returnPrepaidCredit}
        onRefundChange={setRefundAmount}
        onCreditChange={setCreditAmount}
        onAppliedChange={setAppliedAmount}
        onOutOfBandChange={setOutOfBandAmount}
        onCreditExpiresChange={setCreditExpiresAt}
        onAssignAll={assignAllTo}
      />

      {refundAmount.trim() &&
        !isZeroDecimal(refundAmount.trim()) &&
        (controls?.writes === "readonly" ||
          controls?.destructive_armed === false) && (
          <p
            role="status"
            data-testid="credit-note-refund-posture-warning"
            className="border-held/40 bg-held-surface text-held rounded-md border px-3 py-2 text-xs"
          >
            {controls?.writes === "readonly"
              ? "This merchant is in read-only mode: the credit note records locally, while the cash refund waits in Provider Outbox until provider writes are enabled."
              : "Destructive provider actions are disarmed: the credit note records locally, while the cash refund waits in Provider Outbox until armed."}
          </p>
        )}

      <FormField label="Memo (optional)" id="cn-memo">
        <Textarea
          id={adminId("cn-memo")}
          value={memo}
          onChange={(e) => setMemo(e.target.value)}
          rows={2}
          placeholder="Customer-visible note or accounting reference"
        />
      </FormField>

      <CreditNotePreviewCard
        preview={preview}
        loading={previewLoading}
        error={previewError}
        fmtMoney={fmtMoney}
        onRefresh={() => void fetchPreview()}
      />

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
          Cancel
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
          {createMutation.isPending ? "Issuing…" : "Issue credit note"}
        </Button>
      </DialogFooter>
    </form>
  )
}
