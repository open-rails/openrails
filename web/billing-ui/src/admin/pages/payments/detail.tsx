import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { FACT_TILES } from "#orck/admin/lib/tile-grids"
import { useAdminServices } from "#orck/admin/context"
import { HugeiconsIcon } from "@hugeicons/react"
import { ArrowLeft01Icon, Undo02Icon } from "@hugeicons/core-free-icons"
import * as React from "react"
import { Link, useNavigate, useParams } from "#orck/admin/router"

import { useForm } from "@tanstack/react-form"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { Fact } from "#orck/admin/components/fact-card"
import { MissingRecord } from "#orck/admin/components/missing-record"
import { FormFieldErrors } from "#orck/admin/components/form-field-errors"
import {
  StatusBadge,
  statusLabel,
} from "#orck/admin/components/status-badge"
import { Button } from "#orck/admin/components/ui/button"
import {
  Card,
  CardContent,
  CardHeader,
  CardTitle,
} from "#orck/admin/components/ui/card"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "#orck/admin/components/ui/dialog"
import { Input } from "#orck/admin/components/ui/input"
import { Label } from "#orck/admin/components/ui/label"
import { Switch } from "#orck/admin/components/ui/switch"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orck/admin/components/ui/table"
import { REFUNDABLE_RAILS } from "#orck/admin/lib/api/endpoints"
import { ApiError } from "#orck/admin/lib/api/client"
import type { Payment } from "#orck/client/generated/wire"
import { DIALOG_FORM } from "#orck/admin/lib/dialog-width"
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
} from "#orck/admin/lib/format"

import {
  useAdminUpdates,
  useMerchantConfig,
} from "#orck/admin/lib/capabilities"
import { CustomerName } from "#orck/admin/components/customer-name"

export function PaymentDetailPage() {
  const { text: adminText } = useAdminUI()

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

  if (loading)
    return (
      <p className="text-sm text-muted-foreground">
        <AdminMessage id={"Loading…"} />
      </p>
    )
  if (!payment)
    return (
      <MissingRecord
        title="Payment not found"
        error={error}
        back="/payments"
        backLabel="Payments"
      />
    )

  const railRefunds = REFUNDABLE_RAILS.includes(payment.rail ?? "")
  const refundable =
    payment.kind === "charge" &&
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
          aria-label={adminText("Back")}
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
              payment.kind === "charge" ? undefined : adminText(statusLabel(payment.kind)),
              bought,
              customerLabel(customer?.contact) || undefined,
              formatDate(payment.created_at),
            ]
              .filter(Boolean)
              .join(" · ")}
          </p>
          <p className="text-xs [overflow-wrap:anywhere] text-muted-foreground">
            {payment.rail ? railLabel(payment.rail) : adminText(statusLabel(payment.channel))}
            {pspKey ? ` · ${pspKey}` : ""}
            {payment.transaction_id
              ? ` · ${adminText("transaction")} ${payment.transaction_id}`
              : ""}
            {" · "}
            <span className="font-mono">{payment.id}</span>
          </p>
        </div>
        {canUpdate && (
          <div className="sm:ml-auto">
            <RefundDialog
              payment={payment}
              disabled={!refundable}
              disabledNote={refundNote}
            />
          </div>
        )}
      </div>

      <div className={FACT_TILES}>
        <Fact label={adminText("Amount")}>
          {formatNativeAmount(payment.amount, payment.currency)}
        </Fact>
        <Fact label={adminText("Refunded")}>
          {!isZeroDecimal(payment.amount_refunded)
            ? formatNativeAmount(payment.amount_refunded, payment.currency)
            : "—"}
        </Fact>
        <Fact label={adminText("Customer")}>
          <Link className={link} to={`/customers/${payment.customer_id}`}>
            <CustomerName contact={customer?.contact} />
          </Link>
        </Fact>
        <Fact label={adminText("Subscription")}>
          {payment.subscription_id ? (
            <Link
              className={link}
              to={`/subscriptions/${payment.subscription_id}`}
            >
              {adminText("Open its subscription")}
            </Link>
          ) : (
            "—"
          )}
        </Fact>
        <Fact label={adminText("Invoice")}>
          {payment.invoice_id ? (
            <Link className={link} to={`/invoices/${payment.invoice_id}`}>
              {bought ?? adminText("Open its invoice")}
            </Link>
          ) : (
            "—"
          )}
        </Fact>
        <Fact label={adminText("Card")}>{formatCard(payment.card)}</Fact>
        <Fact label={adminText("Created")}>
          {formatDate(payment.created_at)}
        </Fact>
        {payment.refunded_payment_id ? (
          <Fact label={adminText("Reverses")}>
            <Link
              className={link}
              to={`/payments/${payment.refunded_payment_id}`}
            >
              {adminText("Open the charge")}
            </Link>
          </Fact>
        ) : null}
        {payment.reason ? (
          <Fact label={adminText("Reason")}>{payment.reason}</Fact>
        ) : null}
      </div>

      <Card>
        <CardHeader>
          <CardTitle className="text-sm">
            <AdminMessage id={"Refunds"} />
          </CardTitle>
        </CardHeader>
        <CardContent>
          {!payment.refunds?.length ? (
            <p className="text-sm text-muted-foreground">
              <AdminMessage id={"No refunds."} />
            </p>
          ) : (
            <Table>
              <TableHeader>
                <TableRow className="hover:bg-transparent">
                  <TableHead className="text-muted-foreground">
                    <AdminMessage id={"Refund"} />
                  </TableHead>
                  <TableHead className="text-muted-foreground">
                    <AdminMessage id={"Status"} />
                  </TableHead>
                  <TableHead className="text-muted-foreground">
                    <AdminMessage id={"Amount"} />
                  </TableHead>
                  <TableHead className="text-muted-foreground @max-[36rem]/page:hidden">
                    <AdminMessage id={"Created"} />
                  </TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {payment.refunds.map((r) => (
                  <TableRow key={r.id}>
                    <TableCell className="text-xs">
                      <Link className={link} to={`/payments/${r.id}`}>
                        {adminText(statusLabel(r.kind))}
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

function RefundDialog({
  payment,
  disabled,
  disabledNote,
}: {
  payment: Payment
  disabled: boolean
  disabledNote?: string
}) {
  const { toast, toastApiError, adminMutations } = useAdminServices()

  const { id: adminId, text: adminText } = useAdminUI()

  const [open, setOpen] = React.useState(false)
  const remaining = subDecimals(payment.amount, payment.amount_refunded) ?? "0"
  const queryClient = useQueryClient()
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
      revokeAccess: false,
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
          revokeAccess: value.revokeAccess,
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
        revokeAccess: false,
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
        <HugeiconsIcon icon={Undo02Icon} className="size-4" />
        <AdminMessage id={" Refund"} />
      </Button>
      <Dialog open={open} onOpenChange={handleOpenChange}>
        <DialogContent className={DIALOG_FORM}>
          <DialogHeader>
            <DialogTitle>
              <AdminMessage id={"Refund payment"} />
            </DialogTitle>
            <DialogDescription>
              <AdminMessage id={"The money goes back through "} />
              {payment.rail}
              <AdminMessage id={". Up to "} />
              {formatNativeAmount(remaining, payment.currency)}
              <AdminMessage id={" can still be refunded."} />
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
                      <AdminMessage id={"Amount ("} />
                      {payment.currency})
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
                      <AdminMessage id={"Reason (optional)"} />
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
              <form.Field name="revokeAccess">
                {(field) => (
                  <div className="flex items-center gap-2">
                    <Switch
                      id={adminId("refund-revoke")}
                      checked={field.state.value}
                      onCheckedChange={field.handleChange}
                    />
                    <Label htmlFor={adminId("refund-revoke")}>
                      <AdminMessage id={"Also revoke granted access"} />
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
                        <AdminMessage id={"Close"} />
                      </Button>
                      <Button
                        type="submit"
                        variant="destructive"
                        disabled={!amount || !canSubmit || isSubmitting}
                      >
                        {isSubmitting
                          ? adminText("Refunding…")
                          : valid
                            ? `${adminText("Refund")} ${formatNativeAmount(amount, payment.currency)}`
                            : adminText("Refund")}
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
