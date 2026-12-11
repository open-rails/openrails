import { useAdminUI } from "#orba/ui-context"
import { FACT_TILES } from "#orba/lib/tile-grids"
import { useAdminServices } from "#orba/context"
import { HugeiconsIcon } from "@hugeicons/react"
import { ArrowLeft01Icon, Undo02Icon } from "@hugeicons/core-free-icons"
import * as React from "react"
import { Link, useNavigate, useParams } from "#orba/router"

import { useForm } from "@tanstack/react-form"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { Fact } from "#orba/components/fact-card"
import { MissingRecord } from "#orba/components/missing-record"
import { FormFieldErrors } from "#orba/components/form-field-errors"
import { StatusBadge, statusLabel } from "#orba/components/status-badge"
import { Button } from "#orba/components/ui/button"
import {
  Card,
  CardContent,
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
import { Input } from "#orba/components/ui/input"
import { Label } from "#orba/components/ui/label"
import { Switch } from "#orba/components/ui/switch"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orba/components/ui/table"
import { REFUNDABLE_RAILS } from "#orba/lib/api/endpoints"
import { ApiError } from "#orba/lib/api/client"
import type { Payment } from "#orck/wire"
import { DIALOG_FORM } from "#orba/lib/dialog-width"
import {
  compareDecimals,
  customerLabel,
  formatCard,
  formatDate,
  formatMoneyCode,
  formatNativeAmount,
  isPositiveDecimal,
  isZeroDecimal,
  nativeAmountFromInput,
  nativeAmountToInput,
  railLabel,
  subDecimals,
} from "#orba/lib/format"

import { useAdminUpdates, useMerchantConfig } from "#orba/lib/capabilities"
import { CustomerName } from "#orba/components/customer-name"

export function PaymentDetailPage() {
  const { adminQueries, invoiceQueries } = useAdminServices()

  const canUpdate = useAdminUpdates()
  const { id = "" } = useParams()
  const navigate = useNavigate()
  const {
    data: payment,
    isPending: loading,
    error,
  } = useQuery(adminQueries.payment(id))
  const { data: customer } = useQuery(
    adminQueries.customer(payment?.customer_id ?? "")
  )
  const { data: invoices } = useQuery(
    invoiceQueries.byIds(payment?.invoice_id ? [payment.invoice_id] : [])
  )
  const bought = invoices?.data[0]?.lines[0]?.description
  const config = useMerchantConfig()
  const { data: psps } = useQuery({ ...adminQueries.psps(), enabled: config })
  const pspKey = psps?.data.find((p) => p.id === payment?.psp_id)?.key
  const disputePaymentId =
    payment?.kind === "chargeback"
      ? (payment.refunded_payment_id ?? "")
      : payment?.kind === "charge"
        ? payment.id
        : ""
  const { data: disputes } = useQuery({
    ...adminQueries.disputes({ payment_id: disputePaymentId }, 25),
    enabled: Boolean(disputePaymentId),
  })

  if (loading) return <p className="text-sm text-muted-foreground">Loading…</p>
  if (!payment)
    return (
      <MissingRecord
        title="Payment not found"
        error={error}
        back="/payments"
        backLabel="Payments"
      />
    )

  const isCharge = payment.kind === "charge"
  const railRefunds = REFUNDABLE_RAILS.includes(payment.rail ?? "")
  const refundable =
    isCharge &&
    railRefunds &&
    (payment.status === "succeeded" || payment.status === "partially_refunded")
  const refundNote = !payment.rail
    ? `A ${payment.channel} payment is refunded where it was taken`
    : railRefunds
      ? undefined
      : `Refunds are not supported via the ${payment.rail} rail API`
  const link = "text-xs underline-offset-2 hover:underline"

  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-center gap-3">
        <Button
          variant="ghost"
          size="icon"
          onClick={() => navigate(-1)}
          aria-label="Back"
        >
          <HugeiconsIcon icon={ArrowLeft01Icon} className="size-4" />
        </Button>
        <div className="min-w-0">
          <h1 className="flex flex-wrap items-center gap-2 text-2xl font-semibold tracking-tight">
            {formatMoneyCode(payment.amount, payment.currency)}
            <StatusBadge
              status={
                payment.refunds.some((r) => r.kind === "chargeback")
                  ? "disputed"
                  : payment.status
              }
            />
          </h1>
          <p className="text-sm text-muted-foreground">
            {[
              payment.kind === "charge" ? undefined : statusLabel(payment.kind),
              bought,
              customerLabel(customer?.contact) || undefined,
              formatDate(payment.created_at),
            ]
              .filter(Boolean)
              .join(" · ")}
          </p>
          <p className="text-xs [overflow-wrap:anywhere] text-muted-foreground">
            {payment.rail
              ? railLabel(payment.rail)
              : statusLabel(payment.channel)}
            {pspKey ? ` · ${pspKey}` : ""}
            {payment.transaction_id
              ? ` · transaction ${payment.transaction_id}`
              : ""}
            {" · "}
            <span className="font-mono">{payment.id}</span>
          </p>
        </div>
        {canUpdate && isCharge && (
          <div className="sm:ml-auto">
            <RefundDialog
              payment={payment}
              pspKey={pspKey}
              disabled={!refundable}
              disabledNote={refundNote}
            />
          </div>
        )}
      </div>

      <div className={FACT_TILES}>
        <Fact label="Amount">
          {formatNativeAmount(payment.amount, payment.currency)}
        </Fact>
        {isCharge && (
          <Fact label="Refunded">
            {!isZeroDecimal(payment.amount_refunded)
              ? formatNativeAmount(payment.amount_refunded, payment.currency)
              : "—"}
          </Fact>
        )}
        <Fact label="Customer">
          <Link className={link} to={`/customers/${payment.customer_id}`}>
            <CustomerName contact={customer?.contact} />
          </Link>
        </Fact>
        <Fact label="Subscription">
          {payment.subscription_id ? (
            <Link
              className={link}
              to={`/subscriptions/${payment.subscription_id}`}
            >
              Open its subscription
            </Link>
          ) : (
            "—"
          )}
        </Fact>
        <Fact label="Invoice">
          {payment.invoice_id ? (
            <Link className={link} to={`/invoices/${payment.invoice_id}`}>
              {bought ?? "Open its invoice"}
            </Link>
          ) : (
            "—"
          )}
        </Fact>
        <Fact label="Card">{formatCard(payment.card)}</Fact>
        <Fact label="Created">{formatDate(payment.created_at)}</Fact>
        {payment.refunded_payment_id ? (
          <Fact label="Reverses">
            <Link
              className={link}
              to={`/payments/${payment.refunded_payment_id}`}
            >
              Open the charge
            </Link>
          </Fact>
        ) : null}
        {payment.reason ? <Fact label="Reason">{payment.reason}</Fact> : null}
      </div>

      {disputes?.data.length ? (
        <Card>
          <CardHeader>
            <CardTitle className="text-sm">Disputes</CardTitle>
          </CardHeader>
          <CardContent>
            <Table>
              <TableHeader>
                <TableRow className="hover:bg-transparent">
                  <TableHead className="text-muted-foreground">Kind</TableHead>
                  <TableHead className="text-muted-foreground">
                    Status
                  </TableHead>
                  <TableHead className="text-muted-foreground">
                    Reason
                  </TableHead>
                  <TableHead className="text-muted-foreground">
                    Amount
                  </TableHead>
                  <TableHead className="text-muted-foreground @max-[36rem]/page:hidden">
                    Disputed
                  </TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {disputes.data.map((d) => (
                  <TableRow key={d.id}>
                    <TableCell className="text-xs">
                      {statusLabel(d.kind)}
                    </TableCell>
                    <TableCell>
                      <span className="inline-flex flex-wrap items-center gap-1.5">
                        <StatusBadge status={d.status} />
                        {d.sync_status && d.sync_status !== "verified" && (
                          <StatusBadge status={d.sync_status} />
                        )}
                      </span>
                    </TableCell>
                    <TableCell className="text-xs">
                      {statusLabel(d.reason)}
                      {d.reason_code ? ` (${d.reason_code})` : ""}
                    </TableCell>
                    <TableCell>
                      {d.amount && d.currency
                        ? formatNativeAmount(d.amount, d.currency)
                        : "—"}
                    </TableCell>
                    <TableCell className="@max-[36rem]/page:hidden">
                      {formatDate(d.disputed_at)}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </CardContent>
        </Card>
      ) : null}

      {isCharge && (
        <Card>
          <CardHeader>
            <CardTitle className="text-sm">Refunds</CardTitle>
          </CardHeader>
          <CardContent>
            {!payment.refunds?.length ? (
              <p className="text-sm text-muted-foreground">No refunds.</p>
            ) : (
              <Table>
                <TableHeader>
                  <TableRow className="hover:bg-transparent">
                    <TableHead className="text-muted-foreground">
                      Refund
                    </TableHead>
                    <TableHead className="text-muted-foreground">
                      Status
                    </TableHead>
                    <TableHead className="text-muted-foreground">
                      Amount
                    </TableHead>
                    <TableHead className="text-muted-foreground @max-[36rem]/page:hidden">
                      Created
                    </TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {payment.refunds.map((r) => (
                    <TableRow key={r.id}>
                      <TableCell className="text-xs">
                        <Link className={link} to={`/payments/${r.id}`}>
                          {statusLabel(r.kind)}
                        </Link>
                      </TableCell>
                      <TableCell>
                        <StatusBadge status={r.status} />
                      </TableCell>
                      <TableCell>
                        {formatNativeAmount(r.amount, r.currency)}
                      </TableCell>
                      <TableCell className="@max-[36rem]/page:hidden">
                        {formatDate(r.created_at)}
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            )}
          </CardContent>
        </Card>
      )}
    </div>
  )
}

// pendingRefundKey holds, per payment, the Idempotency-Key of a refund
// billing has not settled, across reloads of the page; where session storage
// is out of reach it lives as long as the page.
function pendingRefundKey(paymentId: string) {
  const name = `openrails:pending-refund:${paymentId}`
  let memory: string | null = null
  return {
    get(): string | null {
      try {
        return sessionStorage.getItem(name) ?? memory
      } catch {
        return memory
      }
    },
    set(key: string) {
      memory = key
      try {
        sessionStorage.setItem(name, key)
      } catch {
        // memory holds it
      }
    },
    clear() {
      memory = null
      try {
        sessionStorage.removeItem(name)
      } catch {
        // nothing was stored
      }
    },
  }
}

export function formatRefundChannel(
  rail: string | null | undefined,
  channel: string,
  pspKey?: string
): string {
  if (rail) {
    const label = railLabel(rail)
    return pspKey ? `${pspKey} (${label})` : label
  }
  return statusLabel(channel)
}

function RefundDialog({
  payment,
  pspKey,
  disabled,
  disabledNote,
}: {
  payment: Payment
  pspKey?: string
  disabled: boolean
  disabledNote?: string
}) {
  const { toast, toastApiError, adminMutations, adminQueries } =
    useAdminServices()
  const canReadConfig = useMerchantConfig()

  const { id: adminId } = useAdminUI()

  const [open, setOpen] = React.useState(false)
  const remaining = subDecimals(payment.amount, payment.amount_refunded) ?? "0"
  const queryClient = useQueryClient()
  const { data: controls } = useQuery({
    ...adminQueries.merchantControls(),
    enabled: open && canReadConfig,
  })
  const providerHeld =
    controls?.writes === "readonly" || controls?.destructive_armed === false
  // One refund keeps one key until billing settles it, whatever is edited
  // meanwhile and across reloads: a retry after a lost answer replays it,
  // never refunds again.
  const pending = React.useMemo(
    () => pendingRefundKey(payment.id),
    [payment.id]
  )
  const refund = useMutation(
    adminMutations.refundPayment(
      queryClient,
      payment.id,
      payment.customer_id,
      payment.subscription_id ?? undefined
    )
  )
  const form = useForm({
    defaultValues: {
      amount: nativeAmountToInput(remaining, payment.currency),
      reason: "",
      keepAccess: false,
    },
    onSubmit: async ({ value }) => {
      const amount = nativeAmountFromInput(value.amount, payment.currency)
      if (
        amount === null ||
        !isPositiveDecimal(amount) ||
        compareDecimals(amount, remaining) > 0
      )
        return
      const key = pending.get() ?? crypto.randomUUID()
      pending.set(key)
      try {
        const result = await refund.mutateAsync({
          amount,
          reason: value.reason,
          keepAccess: value.keepAccess,
          idempotencyKey: key,
        })
        pending.clear()
        toast.success(
          result.status === "pending" ? "Refund submitted" : "Refunded"
        )
        handleOpenChange(false)
      } catch (err) {
        const code = err instanceof ApiError ? err.code : undefined
        if (err instanceof ApiError && code === "idempotency_key_reused") {
          settleEarlier(err)
          return
        }
        // Only a decline proves nothing was refunded: the next try is a new
        // refund. Any other failure keeps the key.
        if (code === "refund_failed") pending.clear()
        toastApiError(err, "Refund payment")
      }
    },
  })

  // settleEarlier answers a key an earlier try sent with other terms, by
  // what billing says that try did (the payment is reloaded either way).
  // Only a try that certainly moved no money frees a new key; one that may
  // still be running keeps the key, and asking again tells how it ended.
  const settleEarlier = (err: ApiError) => {
    switch (err.metadata?.state) {
      case "refunded":
        pending.clear()
        toast.warning("This refund was already sent", {
          description:
            "The payment is reloaded with it. Check its refunds before refunding again.",
        })
        handleOpenChange(false)
        return
      case "no_effect":
        pending.clear()
        toast.warning("The earlier attempt didn't go through", {
          description: "Nothing was refunded. Refund again to send this one.",
        })
        return
    }
    toast.warning("The earlier attempt is still processing", {
      description:
        "Nothing new was sent. Check again in a moment: Refund asks billing how it ended.",
    })
  }

  const handleOpenChange = (next: boolean) => {
    setOpen(next)
    if (next) {
      form.reset({
        amount: nativeAmountToInput(remaining, payment.currency),
        reason: "",
        keepAccess: false,
      })
    } else {
      form.reset()
      refund.reset()
    }
  }

  return (
    <>
      <Button
        variant="destructive"
        size="sm"
        disabled={disabled}
        title={disabledNote}
        onClick={() => handleOpenChange(true)}
      >
        <HugeiconsIcon icon={Undo02Icon} className="size-4" /> Refund
      </Button>
      <Dialog open={open} onOpenChange={handleOpenChange}>
        <DialogContent className={DIALOG_FORM}>
          <DialogHeader>
            <DialogTitle>Refund payment</DialogTitle>
            <DialogDescription>
              The money goes back through{" "}
              {formatRefundChannel(payment.rail, payment.channel, pspKey)}. Up
              to {formatNativeAmount(remaining, payment.currency)} can still be
              refunded.
            </DialogDescription>
          </DialogHeader>
          <form
            onSubmit={(event) => {
              event.preventDefault()
              event.stopPropagation()
              void form.handleSubmit()
            }}
            className="grid gap-4"
          >
            {providerHeld && (
              <p
                role="status"
                data-testid="refund-posture-warning"
                className="border-held/40 bg-held-surface text-held rounded-md border px-3 py-2 text-xs"
              >
                {controls?.writes === "readonly"
                  ? "This merchant is in read-only mode: this refund waits in Provider Outbox and will not be sent to the provider until writes are enabled."
                  : "Destructive provider actions are disarmed: this refund waits in Provider Outbox and will not be sent to the provider until armed."}
              </p>
            )}
            <div className="grid gap-3">
              <form.Field
                name="amount"
                validators={{
                  onChange: ({ value }) => {
                    const amount = nativeAmountFromInput(
                      value,
                      payment.currency
                    )
                    if (amount === null || !isPositiveDecimal(amount)) {
                      return "Enter an amount greater than zero"
                    }
                    return compareDecimals(amount, remaining) > 0
                      ? "Amount exceeds the remaining refundable balance"
                      : undefined
                  },
                }}
              >
                {(field) => (
                  <div className="grid gap-1.5">
                    <Label htmlFor={adminId("refund-amount")}>
                      Amount ({payment.currency})
                    </Label>
                    <Input
                      id={adminId("refund-amount")}
                      // Text, not number: a number field changes its value
                      // under the scroll wheel and accepts exponents.
                      type="text"
                      inputMode="decimal"
                      autoComplete="off"
                      value={field.state.value}
                      onBlur={field.handleBlur}
                      onChange={(event) =>
                        field.handleChange(event.target.value)
                      }
                      aria-invalid={field.state.meta.errors.length > 0}
                    />
                    <FormFieldErrors errors={field.state.meta.errors} />
                  </div>
                )}
              </form.Field>
              <form.Field name="reason">
                {(field) => (
                  <div className="grid gap-1.5">
                    <Label htmlFor={adminId("refund-reason")}>
                      Reason (optional)
                    </Label>
                    <Input
                      id={adminId("refund-reason")}
                      value={field.state.value}
                      onBlur={field.handleBlur}
                      onChange={(event) =>
                        field.handleChange(event.target.value)
                      }
                    />
                  </div>
                )}
              </form.Field>
              <form.Field name="keepAccess">
                {(field) => (
                  <div className="flex items-center gap-2">
                    <Switch
                      id={adminId("refund-keep")}
                      checked={field.state.value}
                      onCheckedChange={field.handleChange}
                    />
                    <Label htmlFor={adminId("refund-keep")}>
                      Keep granted access
                    </Label>
                  </div>
                )}
              </form.Field>
            </div>
            <DialogFooter>
              <form.Subscribe
                selector={(state) =>
                  [
                    state.values.amount,
                    state.canSubmit,
                    state.isSubmitting,
                  ] as const
                }
              >
                {([amountInput, canSubmit, isSubmitting]) => {
                  const amount = nativeAmountFromInput(
                    amountInput,
                    payment.currency
                  )
                  const valid =
                    amount !== null &&
                    isPositiveDecimal(amount) &&
                    compareDecimals(amount, remaining) <= 0
                  return (
                    <>
                      <Button
                        type="button"
                        variant="outline"
                        onClick={() => handleOpenChange(false)}
                        disabled={isSubmitting}
                      >
                        Close
                      </Button>
                      <Button
                        type="submit"
                        variant="destructive"
                        disabled={!amount || !canSubmit || isSubmitting}
                      >
                        {isSubmitting
                          ? "Refunding…"
                          : valid
                            ? `Refund ${formatNativeAmount(amount, payment.currency)}`
                            : "Refund"}
                      </Button>
                    </>
                  )
                }}
              </form.Subscribe>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>
    </>
  )
}
