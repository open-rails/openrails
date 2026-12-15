import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { FormField } from "#orba/components/form-field"
import { Badge } from "#orba/components/ui/badge"
import { Button } from "#orba/components/ui/button"
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "#orba/components/ui/card"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "#orba/components/ui/dialog"
import { Textarea } from "#orba/components/ui/textarea"
import { useAdminServices } from "#orba/context"
import { useAdminUpdates } from "#orba/lib/capabilities"
import { DIALOG_FORM } from "#orba/lib/dialog-width"
import {
  formatDate,
  formatMoneyCode,
  formatNativeAmount,
  isPositiveDecimal,
  shortId,
} from "#orba/lib/format"
import { Link } from "#orba/router"
import type { DuplicateResolution } from "#orck/wire"

const STATUS_LABELS: Record<DuplicateResolution["status"], string> = {
  credited: "Credited",
  partially_refunded: "Partially refunded",
  refunded: "Refunded",
}

const STATUS_TONE: Record<DuplicateResolution["status"], string> = {
  credited: "bg-held-surface text-held",
  partially_refunded: "bg-secondary text-secondary-foreground",
  refunded: "bg-active-surface text-active",
}

export function DuplicateResolutionsCard({
  incidentId,
  customerId,
  hideWhenEmpty = true,
}: {
  incidentId?: string
  customerId?: string
  hideWhenEmpty?: boolean
}) {
  const { adminQueries } = useAdminServices()
  const canUpdate = useAdminUpdates()
  const [selected, setSelected] = React.useState<DuplicateResolution | null>(
    null
  )

  const { data, isPending } = useQuery({
    ...adminQueries.duplicateResolutions({
      incident_id: incidentId,
      customer_id: customerId,
      limit: 50,
    }),
    enabled: Boolean(incidentId || customerId),
  })

  const items = data?.data ?? []
  if (isPending && hideWhenEmpty) return null
  if (hideWhenEmpty && items.length === 0) return null

  return (
    <>
      <Card data-testid="duplicate-resolutions-card">
        <CardHeader className="pb-2">
          <CardTitle className="text-sm">Duplicate billing resolutions</CardTitle>
          <CardDescription>
            Same-currency prepaid credits issued for duplicate billing overlap.
            Operators can convert unspent credit into card refunds for eligible
            charges within the 180-day refund window.
          </CardDescription>
        </CardHeader>
        <CardContent className="grid gap-3">
          {items.length === 0 ? (
            <p className="text-sm text-muted-foreground">
              No duplicate billing resolutions recorded.
            </p>
          ) : (
            items.map((res) => {
              const hasRemaining = isPositiveDecimal(res.remaining_credit)
              const hasEligible = isPositiveDecimal(res.refundable_180d_amount)
              const canConvert = canUpdate && hasRemaining && hasEligible
              return (
                <div
                  key={res.id}
                  data-testid={`duplicate-resolution-${res.id}`}
                  className="grid gap-3 rounded-md border p-3 text-sm"
                >
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div className="flex flex-wrap items-center gap-2">
                      <Badge
                        variant="secondary"
                        className={STATUS_TONE[res.status] ?? ""}
                      >
                        {STATUS_LABELS[res.status] ?? res.status}
                      </Badge>
                      <span className="font-mono text-xs text-muted-foreground">
                        {res.id}
                      </span>
                      <span className="text-xs text-muted-foreground">
                        Issued {formatDate(res.created_at)}
                      </span>
                    </div>
                    {canUpdate && (
                      <Button
                        type="button"
                        size="sm"
                        variant={canConvert ? "default" : "outline"}
                        disabled={!canConvert}
                        data-testid="convert-credit-to-refund-button"
                        onClick={() => setSelected(res)}
                      >
                        Convert credit to refund
                      </Button>
                    )}
                  </div>

                  <dl className="grid grid-cols-2 gap-3 text-xs sm:grid-cols-3 lg:grid-cols-5">
                    <div>
                      <dt className="text-muted-foreground">Credit issued</dt>
                      <dd className="font-medium tabular-nums">
                        {formatNativeAmount(res.credit_amount, res.currency)}
                      </dd>
                    </div>
                    <div>
                      <dt className="text-muted-foreground">
                        Spendable credit
                      </dt>
                      <dd className="font-medium tabular-nums">
                        {formatNativeAmount(res.remaining_credit, res.currency)}
                      </dd>
                    </div>
                    <div>
                      <dt className="text-muted-foreground">
                        Refundable (180d)
                      </dt>
                      <dd className="font-medium tabular-nums">
                        {formatMoneyCode(
                          res.refundable_180d_amount,
                          res.currency
                        )}
                        {res.refundable_180d_count > 0
                          ? ` (${res.refundable_180d_count} ${res.refundable_180d_count === 1 ? "charge" : "charges"})`
                          : ""}
                      </dd>
                    </div>
                    <div>
                      <dt className="text-muted-foreground">
                        Cash paid out
                      </dt>
                      <dd className="font-medium tabular-nums">
                        {formatMoneyCode(res.refunded_amount, res.currency)}
                      </dd>
                    </div>
                    <div>
                      <dt className="text-muted-foreground">Refunds pending</dt>
                      <dd className="font-medium tabular-nums">
                        {formatMoneyCode(res.pending_refund_amount, res.currency)}
                      </dd>
                    </div>
                  </dl>

                  <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-muted-foreground">
                    <span>
                      Kept:{" "}
                      <Link
                        to={`/subscriptions/${encodeURIComponent(res.kept_subscription_id)}`}
                        className="font-mono text-foreground underline underline-offset-2"
                      >
                        {shortId(res.kept_subscription_id, 16)}
                      </Link>
                    </span>
                    <span>
                      Duplicate:{" "}
                      <Link
                        to={`/subscriptions/${encodeURIComponent(res.duplicate_subscription_id)}`}
                        className="font-mono text-foreground underline underline-offset-2"
                      >
                        {shortId(res.duplicate_subscription_id, 16)}
                      </Link>
                    </span>
                    {!customerId && (
                      <span>
                        Customer:{" "}
                        <Link
                          to={`/customers/${encodeURIComponent(res.customer_id)}`}
                          className="font-mono text-foreground underline underline-offset-2"
                        >
                          {shortId(res.customer_id, 16)}
                        </Link>
                      </span>
                    )}
                    {!incidentId && res.incident_id && (
                      <span>
                        Incident:{" "}
                        <Link
                          to={`/ops/incidents/${encodeURIComponent(res.incident_id)}`}
                          className="font-mono text-foreground underline underline-offset-2"
                        >
                          {shortId(res.incident_id, 16)}
                        </Link>
                      </span>
                    )}
                  </div>

                  {!hasRemaining ? (
                    <p className="text-xs text-muted-foreground">
                      No credit is currently available to convert.
                    </p>
                  ) : !hasEligible ? (
                    <p className="text-xs text-muted-foreground">
                      No duplicate charges remain eligible within the 180-day
                      card refund window. The remaining balance stays available
                      as prepaid credit.
                    </p>
                  ) : (
                    <p className="text-xs text-muted-foreground">
                      Up to{" "}
                      <strong className="text-foreground">
                        {formatMoneyCode(res.refundable_180d_amount, res.currency)}
                      </strong>{" "}
                      can be converted from remaining credit to card refunds
                      (newest charges first).
                    </p>
                  )}
                </div>
              )
            })
          )}
        </CardContent>
      </Card>

      {selected && (
        <ConvertCreditToRefundDialog
          resolution={selected}
          onClose={() => setSelected(null)}
        />
      )}
    </>
  )
}

function ConvertCreditToRefundDialog({
  resolution,
  onClose,
}: {
  resolution: DuplicateResolution
  onClose: () => void
}) {
  const { adminMutations, toast, toastApiError } = useAdminServices()
  const queryClient = useQueryClient()
  const convert = useMutation(
    adminMutations.convertDuplicateResolutionToRefund(queryClient)
  )
  const [reason, setReason] = React.useState("")

  const [confirmation, setConfirmation] = React.useState<
    { idempotencyKey: string; reason: string } | undefined
  >()

  const submit = async () => {
    const request = confirmation ?? { idempotencyKey: crypto.randomUUID(), reason: reason.trim() }
    setConfirmation(request)
    try {
      const result = await convert.mutateAsync({
        id: resolution.id,
        ...request,
      })
      const { currency, refunded_amount, pending_refund_amount, remaining_credit } = result.resolution
      const returned = isPositiveDecimal(result.returned.amount)
        ? `${formatMoneyCode(result.returned.amount, currency)} returned to credit. `
        : ""
      const amounts = [
        `${formatMoneyCode(refunded_amount, currency)} paid out`,
        `${formatMoneyCode(pending_refund_amount, currency)} pending`,
        `${formatNativeAmount(remaining_credit, currency)} spendable credit`,
      ]
      const message = returned + amounts.join(", ")
      if (isPositiveDecimal(result.settled.amount)) toast.success(message)
      else toast.info(message)
      onClose()
    } catch (err) {
      toastApiError(err, "Convert credit to refund")
    }
  }

  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open && !convert.isPending) onClose()
      }}
    >
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>Convert credit to card refund?</DialogTitle>
          <DialogDescription>
            Debits the customer&apos;s remaining duplicate-overlap credit first
            (preventing double-dipping) and queues card refunds on the newest
            eligible duplicate charges within the 180-day window.
          </DialogDescription>
        </DialogHeader>
        <div className="grid gap-4 text-sm">
          <dl className="grid grid-cols-2 gap-3 rounded-md border bg-muted/40 p-3 text-xs">
            <div>
              <dt className="text-muted-foreground">Spendable credit</dt>
              <dd className="font-medium tabular-nums">
                {formatNativeAmount(
                  resolution.remaining_credit,
                  resolution.currency
                )}
              </dd>
            </div>
            <div>
              <dt className="text-muted-foreground">
                Eligible 180-day charges
              </dt>
              <dd className="font-medium tabular-nums">
                {formatMoneyCode(
                  resolution.refundable_180d_amount,
                  resolution.currency
                )}{" "}
                ({resolution.refundable_180d_count})
              </dd>
            </div>
            <div className="col-span-2 border-t pt-2">
              <dt className="text-muted-foreground">
                Maximum refund to issue
              </dt>
              <dd className="text-sm font-semibold tabular-nums">
                {formatMoneyCode(resolution.refundable_180d_amount, resolution.currency)}
              </dd>
            </div>
          </dl>
          <FormField id="convert-refund-reason" label="Reason (optional)">
            <Textarea
              id="convert-refund-reason"
              rows={2}
              value={reason}
              onChange={(e) => setReason(e.target.value)}
              placeholder="Customer requested refund to original card"
              disabled={confirmation !== undefined}
              maxLength={1024}
            />
          </FormField>
        </div>
        <DialogFooter>
          <Button
            type="button"
            variant="outline"
            onClick={onClose}
            disabled={convert.isPending}
          >
            Cancel
          </Button>
          <Button
            type="button"
            onClick={() => void submit()}
            disabled={convert.isPending}
            data-testid="confirm-convert-credit-to-refund"
          >
            {convert.isPending ? "Converting…" : confirmation ? "Retry confirmation" : "Convert credit to refund"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
