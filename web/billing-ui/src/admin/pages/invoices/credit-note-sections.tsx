import { Button } from "#orba/components/ui/button"
import { Input } from "#orba/components/ui/input"
import { Label } from "#orba/components/ui/label"
import { isZeroDecimal, subDecimals, type UnitScales } from "#orba/lib/format"
import { useAdminUI } from "#orba/ui-context"
import type { CreditNotePreview, Invoice } from "#orck/wire"

import { toEditableScaledAmount, type DraftLine } from "./credit-note-model"

export function CreditNoteLinesSection({
  lines,
  invoice,
  unitScales,
  displayCurrency,
  fmtMoney,
  onAddLine,
  onUpdateLine,
  onRemoveLine,
}: {
  lines: DraftLine[]
  invoice?: Invoice
  unitScales: UnitScales
  displayCurrency: string
  fmtMoney: (amt: string, cur: string) => string
  onAddLine: () => void
  onUpdateLine: (key: string, patch: Partial<DraftLine>) => void
  onRemoveLine: (key: string) => void
}) {
  return (
    <div className="grid gap-2">
      <div className="flex items-center justify-between">
        <Label>Lines</Label>
        <Button type="button" size="sm" variant="outline" onClick={onAddLine}>
          Add line
        </Button>
      </div>
      <div className="grid gap-3">
        {lines.map((line, index) => (
          <div key={line.key} className="grid gap-2 rounded-md border p-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="flex flex-wrap items-center gap-2">
                <select
                  aria-label={`Line ${index + 1} Type`}
                  className="h-8 rounded-md border bg-background px-2 text-xs"
                  value={line.type}
                  onChange={(e) => {
                    const nextType = e.target.value as DraftLine["type"]
                    const firstLine = invoice?.lines[0]
                    const firstNet = firstLine
                      ? (subDecimals(
                          firstLine.amount,
                          firstLine.discount_amount ?? "0"
                        ) ?? firstLine.amount)
                      : undefined
                    onUpdateLine(line.key, {
                      type: nextType,
                      invoiceLineId:
                        nextType === "invoice_line_item"
                          ? (firstLine?.id ?? "")
                          : "",
                      description:
                        nextType === "invoice_line_item" && firstLine
                          ? firstLine.description
                          : line.description,
                      amount:
                        nextType === "invoice_line_item" && firstNet && invoice
                          ? toEditableScaledAmount(
                              firstNet,
                              invoice.currency,
                              unitScales
                            )
                          : line.amount,
                    })
                  }}
                >
                  <option value="invoice_line_item">Invoice line item</option>
                  <option value="custom_line_item">Custom line item</option>
                </select>

                {line.type === "invoice_line_item" &&
                invoice &&
                invoice.lines.length > 0 ? (
                  <select
                    aria-label={`Line ${index + 1} Invoice line`}
                    className="h-8 max-w-xs rounded-md border bg-background px-2 text-xs"
                    value={line.invoiceLineId}
                    onChange={(e) => {
                      const picked = invoice.lines.find(
                        (il) => il.id === e.target.value
                      )
                      const pickedNet = picked
                        ? (subDecimals(
                            picked.amount,
                            picked.discount_amount ?? "0"
                          ) ?? picked.amount)
                        : undefined
                      onUpdateLine(line.key, {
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
                    <option value="">Choose invoice line…</option>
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
                    aria-label={`Line ${index + 1} Invoice line ID`}
                    className="h-8 w-48 font-mono text-xs"
                    value={line.invoiceLineId}
                    onChange={(e) =>
                      onUpdateLine(line.key, {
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
                  onClick={() => onRemoveLine(line.key)}
                >
                  Remove
                </Button>
              )}
            </div>

            <div className="grid gap-2 sm:grid-cols-[1fr_8rem_8rem]">
              <Input
                aria-label={`Line ${index + 1} Description`}
                value={line.description}
                onChange={(e) =>
                  onUpdateLine(line.key, { description: e.target.value })
                }
                placeholder="Line description"
              />
              <Input
                aria-label={`Line ${index + 1} Amount`}
                inputMode="decimal"
                value={line.amount}
                onChange={(e) =>
                  onUpdateLine(line.key, { amount: e.target.value })
                }
                placeholder={`Amount (${displayCurrency})`}
              />
              <Input
                aria-label={`Line ${index + 1} Tax`}
                inputMode="decimal"
                value={line.taxAmount}
                onChange={(e) =>
                  onUpdateLine(line.key, { taxAmount: e.target.value })
                }
                placeholder="Tax (opt.)"
              />
            </div>
          </div>
        ))}
      </div>
    </div>
  )
}

export function CreditNoteAllocationsSection({
  isMerchantUnit,
  refundExhausted,
  canCashRefund,
  canApplyToInvoice,
  applyDisabledReason,
  refundAmount,
  creditAmount,
  appliedAmount,
  outOfBandAmount,
  creditExpiresAt,
  returnPrepaidCredit,
  onRefundChange,
  onCreditChange,
  onAppliedChange,
  onOutOfBandChange,
  onCreditExpiresChange,
  onAssignAll,
}: {
  isMerchantUnit: boolean
  refundExhausted: boolean
  canCashRefund: boolean
  canApplyToInvoice: boolean
  applyDisabledReason?: string
  refundAmount: string
  creditAmount: string
  appliedAmount: string
  outOfBandAmount: string
  creditExpiresAt: string
  returnPrepaidCredit: boolean
  onRefundChange: (value: string) => void
  onCreditChange: (value: string) => void
  onAppliedChange: (value: string) => void
  onOutOfBandChange: (value: string) => void
  onCreditExpiresChange: (value: string) => void
  onAssignAll: (bucket: "refund" | "credit" | "applied" | "out_of_band") => void
}) {
  const { id: adminId } = useAdminUI()

  return (
    <div className="grid gap-2">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <Label>Allocations</Label>
        <div className="flex flex-wrap gap-1">
          <Button
            type="button"
            size="sm"
            variant="ghost"
            disabled={!canCashRefund}
            title={
              isMerchantUnit
                ? "Cash refunds are unavailable for merchant unit invoices."
                : refundExhausted
                  ? "No refundable payment balance remains on this invoice."
                  : undefined
            }
            onClick={() => onAssignAll("refund")}
          >
            All to refund
          </Button>
          <Button
            type="button"
            size="sm"
            variant="ghost"
            onClick={() => onAssignAll("credit")}
          >
            All to wallet credit
          </Button>
          {canApplyToInvoice && (
            <Button
              type="button"
              size="sm"
              variant="ghost"
              onClick={() => onAssignAll("applied")}
            >
              All to open invoice
            </Button>
          )}
          <Button
            type="button"
            size="sm"
            variant="ghost"
            onClick={() => onAssignAll("out_of_band")}
          >
            All out of band
          </Button>
        </div>
      </div>
      <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
        <div className="grid gap-1">
          <Label htmlFor={adminId("cn-refund-amount")} className="text-xs">
            Cash refund
          </Label>
          <Input
            id={adminId("cn-refund-amount")}
            inputMode="decimal"
            value={isMerchantUnit ? "" : refundAmount}
            disabled={!canCashRefund}
            onChange={(e) => onRefundChange(e.target.value)}
            placeholder="0.00"
          />
        </div>
        <div className="grid gap-1">
          <Label htmlFor={adminId("cn-credit-amount")} className="text-xs">
            Wallet credit
          </Label>
          <Input
            id={adminId("cn-credit-amount")}
            inputMode="decimal"
            value={creditAmount}
            readOnly={returnPrepaidCredit}
            onChange={(e) => onCreditChange(e.target.value)}
            placeholder="0.00"
          />
        </div>
        <div className="grid gap-1">
          <Label htmlFor={adminId("cn-applied-amount")} className="text-xs">
            Apply to invoice
          </Label>
          <Input
            id={adminId("cn-applied-amount")}
            inputMode="decimal"
            value={canApplyToInvoice ? appliedAmount : ""}
            disabled={!canApplyToInvoice}
            title={
              !canApplyToInvoice
                ? (applyDisabledReason ??
                  "Available only for open, engine-collected non-subscription invoices without a payment in progress.")
                : undefined
            }
            onChange={(e) => onAppliedChange(e.target.value)}
            placeholder="0.00"
          />
        </div>
        <div className="grid gap-1">
          <Label htmlFor={adminId("cn-oob-amount")} className="text-xs">
            Out of band
          </Label>
          <Input
            id={adminId("cn-oob-amount")}
            inputMode="decimal"
            value={outOfBandAmount}
            onChange={(e) => onOutOfBandChange(e.target.value)}
            placeholder="0.00"
          />
        </div>
      </div>
      {!canApplyToInvoice && applyDisabledReason && (
        <p className="text-xs text-muted-foreground">{applyDisabledReason}</p>
      )}
      {!returnPrepaidCredit &&
        creditAmount.trim() &&
        !isZeroDecimal(creditAmount.trim()) && (
          <div className="grid max-w-xs gap-1">
            <Label htmlFor={adminId("cn-credit-expires")} className="text-xs">
              Wallet credit expires (optional)
            </Label>
            <Input
              id={adminId("cn-credit-expires")}
              type="datetime-local"
              value={creditExpiresAt}
              onChange={(e) => onCreditExpiresChange(e.target.value)}
            />
          </div>
        )}
    </div>
  )
}

export function CreditNotePreviewCard({
  preview,
  loading,
  error,
  fmtMoney,
  onRefresh,
}: {
  preview: CreditNotePreview | null
  loading: boolean
  error: string | null
  fmtMoney: (amt: string, cur: string) => string
  onRefresh: () => void
}) {
  return (
    <div
      className="rounded-md border bg-muted/30 p-3 text-sm"
      data-testid="credit-note-preview"
    >
      <div className="mb-2 flex items-center justify-between gap-2">
        <span className="font-medium">Live preview</span>
        <Button
          type="button"
          size="sm"
          variant="ghost"
          disabled={loading}
          onClick={onRefresh}
        >
          {loading ? "Calculating…" : "Refresh preview"}
        </Button>
      </div>
      {error ? (
        <p role="alert" className="text-xs text-destructive">
          {error}
        </p>
      ) : preview ? (
        <div className="grid gap-2">
          <dl className="grid grid-cols-2 gap-x-4 gap-y-1 text-xs sm:grid-cols-3">
            <div>
              <dt className="text-muted-foreground">Remaining creditable</dt>
              <dd className="font-medium tabular-nums">
                {fmtMoney(preview.remaining_creditable, preview.currency)}
              </dd>
            </div>
            <div>
              <dt className="text-muted-foreground">Refundable remaining</dt>
              <dd className="font-medium tabular-nums">
                {fmtMoney(preview.refundable_remaining, preview.currency)}
              </dd>
            </div>
            <div>
              <dt className="text-muted-foreground">Invoice amount due</dt>
              <dd className="font-medium tabular-nums">
                {fmtMoney(preview.invoice_amount_due, preview.currency)}
              </dd>
            </div>
          </dl>
          <dl className="grid grid-cols-2 gap-x-4 gap-y-1 border-t pt-2 text-xs sm:grid-cols-4">
            <div>
              <dt className="text-muted-foreground">Subtotal</dt>
              <dd className="font-medium tabular-nums">
                {fmtMoney(preview.subtotal, preview.currency)}
              </dd>
            </div>
            <div>
              <dt className="text-muted-foreground">Exclusive tax</dt>
              <dd className="font-medium tabular-nums">
                {fmtMoney(preview.tax_amount, preview.currency)}
              </dd>
            </div>
            <div>
              <dt className="text-muted-foreground">Inclusive tax</dt>
              <dd className="font-medium tabular-nums">
                {fmtMoney(preview.tax_inclusive_amount, preview.currency)}
              </dd>
            </div>
            <div>
              <dt className="text-muted-foreground">Credit note total</dt>
              <dd className="text-sm font-semibold tabular-nums">
                {fmtMoney(preview.total, preview.currency)}
              </dd>
            </div>
          </dl>
        </div>
      ) : (
        <p className="text-xs text-muted-foreground">
          Enter lines and allocations to preview remaining ceilings and tax
          reversal.
        </p>
      )}
    </div>
  )
}
