import { priceAmountLabel } from "#orba/pages/catalog/price-format"
import { AdminMessage, useAdminUI } from "#orba/ui-context"
import { FACT_TILES } from "#orba/lib/tile-grids"
import { useAdminServices } from "#orba/context"
import { HugeiconsIcon } from "@hugeicons/react"
import { ArrowLeft01Icon } from "@hugeicons/core-free-icons"
import * as React from "react"
import { Link, useNavigate, useParams } from "#orba/router"

import { useForm, useStore } from "@tanstack/react-form"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { Fact } from "#orba/components/fact-card"
import { MissingRecord } from "#orba/components/missing-record"
import { FormFieldErrors } from "#orba/components/form-field-errors"
import { StatusBadge, statusLabel } from "#orba/components/status-badge"
import { TypedConfirmDialog } from "#orba/components/typed-confirm-dialog"
import { Badge } from "#orba/components/ui/badge"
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
  DialogTrigger,
} from "#orba/components/ui/dialog"
import { Input } from "#orba/components/ui/input"
import { Label } from "#orba/components/ui/label"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "#orba/components/ui/select"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orba/components/ui/table"
import type { ScheduledChange } from "#orba/lib/api/types"
import { DIALOG_FORM } from "#orba/lib/dialog-width"
import {
  customerLabel,
  formatCard,
  formatCardExpiry,
  formatCycle,
  formatDate,
  formatDay,
  formatMoneyCode,
  formatMonthly,
  formatNativeAmount,
  railLabel,
} from "#orba/lib/format"

import { ChangeSubscriptionDialog } from "#orba/pages/subscriptions/change-subscription-dialog"
import { dunningSummary } from "#orba/pages/subscriptions/dunning"
import {
  useAdminUpdates,
  useMerchantConfig,
} from "#orba/lib/capabilities"
import { SubscriptionHistory, SubscriptionRenewals } from "./history"
import {
  ProviderSyncBadge,
  SubscriptionStatus,
  endSeen,
  statusLabel as subscriptionStatusLabel,
} from "./status"
import { CustomerName } from "#orba/components/customer-name"

export function SubscriptionDetailPage() {
  const { text: adminText } = useAdminUI()

  const { adminQueries } = useAdminServices()

  const canUpdate = useAdminUpdates()
  const { id = "" } = useParams()
  const navigate = useNavigate()
  const {
    data: sub,
    isPending: loading,
    error,
  } = useQuery(adminQueries.subscription(id))
  const { data: paymentPage } = useQuery(
    adminQueries.payments({ subscription_id: id }, 20)
  )
  const payments = paymentPage?.data ?? []
  const { data: customer } = useQuery(
    adminQueries.customer(sub?.customer_id ?? "")
  )
  const config = useMerchantConfig()
  const { data: psps } = useQuery({ ...adminQueries.psps(), enabled: config })
  if (loading)
    return (
      <p className="text-sm text-muted-foreground">
        <AdminMessage id={"Loading…"} />
      </p>
    )
  if (!sub)
    return (
      <MissingRecord
        title="Subscription not found"
        error={error}
        back="/subscriptions"
        backLabel="Subscriptions"
      />
    )

  const cancellable = sub.status !== "ended"
  // What the server changes: the plan and card of an active or past-due
  // subscription, or the card of a renewal OpenRails can resume, when
  // OpenRails charges an NMI or Stripe card or NMI runs the schedule.
  const changeable = sub.status === "active" || sub.status === "past_due"
  const cardChangeable =
    sub.collection_policy === "engine"
      ? (sub.rail === "nmi" || sub.rail === "stripe") &&
        (changeable || sub.resumable)
      : sub.rail === "nmi" && changeable
  const customerNamed = customerLabel(customer?.contact) || undefined
  const planName = sub.product?.display_name
  const pspKey = psps?.data.find((p) => p.id === sub.psp_id)?.key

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
            {planName ?? adminText("Unknown product")}
            <SubscriptionStatus sub={sub} />
          </h1>
          <p className="text-sm text-muted-foreground" data-terms="">
            {sub.terms
              ? formatCycle(sub.terms)
              : adminText("Amount pending provider read")}
          </p>
          <p className="text-xs [overflow-wrap:anywhere] text-muted-foreground">
            {railLabel(sub.rail)}
            {pspKey ? ` · ${pspKey}` : ""}
            {sub.rail_subscription_id
              ? ` · ${adminText("its id there")} ${sub.rail_subscription_id}`
              : ""}
            {" · "}
            <span className="font-mono">{sub.id}</span>
          </p>
        </div>
        <div className="flex flex-wrap gap-2 sm:ml-auto">
          {canUpdate && sub.resumable && (
            <ResumeButton id={sub.id} customerId={sub.customer_id} />
          )}
          {canUpdate && changeable && (
            <ChangeSubscriptionDialog
              subscriptionId={sub.id}
              customerId={sub.customer_id}
              product={sub.product}
              price={sub.price}
              quantity={sub.quantity}
              scheduledChange={sub.scheduled_change}
            />
          )}
          {canUpdate && cardChangeable && (
            <ChangePaymentMethodDialog
              subscriptionId={sub.id}
              customerId={sub.customer_id}
              rail={sub.rail}
            />
          )}
          {canUpdate && cancellable && (
            <CancelDialog
              id={sub.id}
              customerId={sub.customer_id}
              customer={customerNamed}
              plan={planName}
              periodEnd={sub.current_period_ends_at}
            />
          )}
        </div>
      </div>

      <div className={FACT_TILES}>
        <Fact label={adminText("Customer")}>
          <Link
            className="text-xs underline-offset-2 hover:underline"
            to={`/customers/${sub.customer_id}`}
          >
            <CustomerName contact={customer?.contact} />
          </Link>
        </Fact>
        <Fact label={adminText("Amount")}>
          {sub.terms ? (
            <span className="flex flex-col">
              <span>{formatMonthly(sub.terms)}</span>
              <span className="text-xs text-muted-foreground">
                {sub.terms.source === "provider"
                  ? `${adminText("As")} ${railLabel(sub.rail)} ${adminText("states it")}`
                  : adminText("Its price")}
              </span>
            </span>
          ) : (
            <span className="text-muted-foreground">
              {adminText("Pending provider read")}
            </span>
          )}
        </Fact>
        <Fact label={adminText("Status")}>
          <span className="flex flex-col">
            <span>{subscriptionStatusLabel(sub, adminText)}</span>
            {endSeen(sub) && (
              <span className="text-xs text-muted-foreground">
                {adminText(endSeen(sub)!)}
              </span>
            )}
            {sub.dunning && (
              <span className="text-xs text-muted-foreground">
                {dunningSummary(sub.dunning)}
              </span>
            )}
          </span>
        </Fact>
        <Fact label={adminText("Started")}>
          {sub.started_at ? formatDay(sub.started_at) : adminText("Unknown")}
        </Fact>
        <Fact
          label={adminText(
            sub.status === "ended" ? "Ended" : "Current period"
          )}
        >
          {sub.status === "ended" ? (
            sub.ended_at ? (
              formatDay(sub.ended_at)
            ) : (
              adminText("Unknown")
            )
          ) : (
            <>
              {sub.current_period_starts_at || !sub.current_period_ends_at
                ? formatDay(sub.current_period_starts_at)
                : adminText("Unknown")}{" "}
              → {formatDay(sub.current_period_ends_at)}
            </>
          )}
        </Fact>
        <Fact label={adminText("Card")}>
          {sub.card ? (
            <span className="flex flex-col">
              <span>{formatCard(sub.card)}</span>
              <span className="text-xs text-muted-foreground">
                {adminText("Expires")} {formatCardExpiry(sub.card)}
              </span>
            </span>
          ) : sub.collection_policy !== "engine" ? (
            <span className="text-muted-foreground">
              {adminText("Pending provider read")}
            </span>
          ) : (
            "—"
          )}
        </Fact>
        <Fact label={adminText("MRR")}>
          {sub.mrr ? formatMoneyCode(sub.mrr.amount, sub.mrr.currency) : "—"}
        </Fact>
        <Fact label={adminText("At risk")}>
          {sub.mrr_risk
            ? sub.mrr_risk.reasons
                .map((r) => adminText(riskReason[r] ?? statusLabel(r)))
                .join(", ")
            : adminText("No")}
        </Fact>
        {sub.provider_schedule && (
          <Fact label={adminText("Provider sync")}>
            <span className="flex flex-col gap-1" data-provider-sync-detail="">
              <span className="flex flex-wrap items-center gap-1.5">
                <ProviderSyncBadge schedule={sub.provider_schedule} />
                {sub.provider_schedule.status && (
                  <span className="text-xs text-muted-foreground">
                    {adminText(statusLabel(sub.provider_schedule.status))}
                  </span>
                )}
              </span>
              <span className="text-xs text-muted-foreground">
                {sub.provider_schedule.observed_at
                  ? `${adminText("Observed")} ${formatDate(sub.provider_schedule.observed_at)}`
                  : adminText("Not yet observed at provider")}
              </span>
              {sub.provider_schedule.next_billing_at && (
                <span className="text-xs text-muted-foreground">
                  {adminText("Next billing")}{" "}
                  {formatDay(sub.provider_schedule.next_billing_at)}
                </span>
              )}
            </span>
          </Fact>
        )}
        {sub.quantity !== null && (
          <Fact label={adminText("Seats")}>
            {sub.quantity}
            {sub.scheduled_change?.quantity != null &&
              ` → ${sub.scheduled_change.quantity} at renewal`}
          </Fact>
        )}
        {sub.scheduled_change && (
          <Fact label={adminText("At renewal")}>
            <ScheduledChangeBadge change={sub.scheduled_change} />
          </Fact>
        )}
        {sub.dunning && (
          <Fact
            label={adminText(
              sub.dunning.waiting_for_new_card ? "Card deadline" : "Final retry"
            )}
          >
            {formatDate(sub.dunning.final_retry_at)}
          </Fact>
        )}
        {sub.dunning?.last_failure_reason && (
          <Fact label={adminText("Last decline")}>
            {adminText(statusLabel(sub.dunning.last_failure_reason))}
          </Fact>
        )}
        {/* Who canceled is known even when no source dated the decision. */}
        <Fact label={adminText("Canceled")}>
          {sub.canceled_at || sub.cancel_type ? (
            <span className="flex flex-col">
              {sub.canceled_at && <span>{formatDay(sub.canceled_at)}</span>}
              {sub.cancel_type && (
                <span className="text-xs text-muted-foreground">
                  {adminText(canceledBy[sub.cancel_type] ?? "Unknown reason")}
                </span>
              )}
            </span>
          ) : (
            "—"
          )}
        </Fact>
      </div>

      <Card>
        <CardHeader>
          <CardTitle className="text-sm">
            <AdminMessage id={"Payments"} />
          </CardTitle>
        </CardHeader>
        <CardContent>
          {!payments.length ? (
            <p className="text-sm text-muted-foreground">
              <AdminMessage id={"No payments recorded."} />
            </p>
          ) : (
            <Table>
              <TableHeader>
                <TableRow className="hover:bg-transparent">
                  <TableHead className="text-muted-foreground">
                    <AdminMessage id={"Date"} />
                  </TableHead>
                  <TableHead className="text-muted-foreground">
                    <AdminMessage id={"Status"} />
                  </TableHead>
                  <TableHead className="text-muted-foreground @max-[36rem]/page:hidden">
                    <AdminMessage id={"Kind"} />
                  </TableHead>
                  <TableHead className="text-muted-foreground">
                    <AdminMessage id={"Amount"} />
                  </TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {payments.map((p) => (
                  <TableRow key={p.id}>
                    <TableCell>
                      <Link
                        className="text-xs underline-offset-2 hover:underline"
                        to={`/payments/${p.id}`}
                      >
                        {formatDay(p.created_at)}
                      </Link>
                    </TableCell>
                    <TableCell>
                      <StatusBadge status={p.status} />
                    </TableCell>
                    <TableCell className="@max-[36rem]/page:hidden">
                      {adminText(statusLabel(p.kind))}
                    </TableCell>
                    <TableCell>
                      {formatNativeAmount(p.amount, p.currency)}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
        </CardContent>
      </Card>
      <SubscriptionRenewals subscriptionId={sub.id} />
      <SubscriptionHistory subscriptionId={sub.id} />
    </div>
  )
}

// canceledBy says who ended a subscription, by its cancel_type.
const canceledBy: Record<string, string> = {
  user: "By the member",
  merchant: "By you",
  expired: "Payment failed",
  chargeback: "After a chargeback",
  upgrade: "Changed plan",
  provider: "At its provider, no reason given",
  abandoned: "First payment never completed",
  unknown: "Unknown reason",
}

// riskReason says why a subscription's MRR is at risk.
const riskReason: Record<string, string> = {
  past_due: "Past due",
  needs_payment_method: "Awaiting payment method",
  unverified: "Unconfirmed by its provider",
  renewal_declined: "Last renewal declined",
  card_expiring: "Card expires before renewal",
  delinquent: "Customer is delinquent",
}

function CancelDialog({
  id,
  customerId,
  customer,
  plan,
  periodEnd,
}: {
  id: string
  customerId?: string
  customer?: string
  plan?: string
  periodEnd: string | null
}) {
  const { toast, toastApiError, adminMutations } = useAdminServices()

  const { text: adminText, id: adminId } = useAdminUI()

  const [open, setOpen] = React.useState(false)
  const queryClient = useQueryClient()
  const cancel = useMutation(
    adminMutations.cancelSubscription(queryClient, id, customerId)
  )
  const form = useForm({
    defaultValues: { reason: "", revokeAccess: false },
  })
  const revokeAccess = useStore(
    form.store,
    (state) => state.values.revokeAccess
  )
  const who = customer ?? adminText("The customer")
  const access = plan ?? adminText("their access")

  const handleOpenChange = (next: boolean) => {
    setOpen(next)
    if (!next) {
      form.reset()
      cancel.reset()
    }
  }

  return (
    <>
      <Button variant="destructive" size="sm" onClick={() => setOpen(true)}>
        <AdminMessage id={"Cancel membership"} />
      </Button>
      <TypedConfirmDialog
        open={open}
        onOpenChange={handleOpenChange}
        title={adminText("Cancel this membership?")}
        description={`${adminText(
          "Renewal stops now and can't be restarted from here."
        )} ${
          revokeAccess
            ? `${who} ${adminText("loses")} ${access} ${adminText("now. No refund is made.")}`
            : `${who} ${adminText("keeps")} ${access} ${
                periodEnd
                  ? `${adminText("until")} ${formatDay(periodEnd)}.`
                  : adminText("until the current period ends.")
              }`
        }`}
        confirmationWord="CANCEL"
        actionLabel={adminText("Cancel membership")}
        onConfirm={async () => {
          try {
            await cancel.mutateAsync(form.state.values)
            toast.success("Subscription canceled")
          } catch (err) {
            toastApiError(err, "Cancel subscription")
            throw err
          }
        }}
      >
        <div className="grid gap-3">
          <form.Field name="reason">
            {(field) => (
              <div className="grid gap-1.5">
                <Label htmlFor={adminId("cancel-reason")}>
                  <AdminMessage id={"Reason"} />
                </Label>
                <Input
                  id={adminId("cancel-reason")}
                  value={field.state.value}
                  onBlur={field.handleBlur}
                  onChange={(event) => field.handleChange(event.target.value)}
                  placeholder={adminText("why is this being canceled?")}
                />
              </div>
            )}
          </form.Field>
          <form.Field name="revokeAccess">
            {(field) => (
              <Label className="flex min-h-10 items-center gap-2 font-normal">
                <input
                  type="checkbox"
                  className="size-4 accent-destructive"
                  checked={field.state.value}
                  onChange={(event) => field.handleChange(event.target.checked)}
                />
                <AdminMessage
                  id={"End access now instead (no refund is made)"}
                />
              </Label>
            )}
          </form.Field>
        </div>
      </TypedConfirmDialog>
    </>
  )
}

function ResumeButton({ id, customerId }: { id: string; customerId?: string }) {
  const { toast, toastApiError, adminMutations } = useAdminServices()

  const queryClient = useQueryClient()
  const resume = useMutation(
    adminMutations.resumeSubscription(queryClient, id, customerId)
  )
  return (
    <Button
      variant="outline"
      size="sm"
      disabled={resume.isPending}
      onClick={async () => {
        try {
          await resume.mutateAsync()
          toast.success("Resume queued")
        } catch (err) {
          toastApiError(err, "Resume subscription")
        }
      }}
    >
      {resume.isPending ? "Queuing…" : "Resume"}
    </Button>
  )
}

// The choice that makes the subscription follow the customer's default card.
const FOLLOW_DEFAULT = "default"

function ChangePaymentMethodDialog({
  subscriptionId,
  customerId,
  rail,
}: {
  subscriptionId: string
  customerId?: string
  rail: string
}) {
  const { toast, toastApiError, adminMutations, adminQueries } =
    useAdminServices()

  const { id: adminId, text: adminText } = useAdminUI()

  const [open, setOpen] = React.useState(false)
  const queryClient = useQueryClient()
  const changePaymentMethod = useMutation(
    adminMutations.changeSubscriptionPaymentMethod(
      queryClient,
      subscriptionId,
      customerId
    )
  )
  const { data: pms } = useQuery(
    adminQueries.customerPaymentMethods(open ? customerId : undefined)
  )
  const form = useForm({
    defaultValues: { paymentMethodId: "" },
    onSubmit: async ({ value }) => {
      try {
        await changePaymentMethod.mutateAsync(
          value.paymentMethodId === FOLLOW_DEFAULT
            ? null
            : value.paymentMethodId
        )
        toast.success("Payment method updated")
        handleOpenChange(false)
      } catch (err) {
        toastApiError(err, "Change payment method")
      }
    },
  })

  const handleOpenChange = (next: boolean) => {
    setOpen(next)
    if (!next) {
      form.reset()
      changePaymentMethod.reset()
    }
  }

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogTrigger
        render={
          <Button variant="outline" size="sm">
            <AdminMessage id={"Change payment method"} />
          </Button>
        }
      />
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>
            <AdminMessage id={"Change payment method"} />
          </DialogTitle>
          <DialogDescription>
            <AdminMessage
              id={
                "Points future renewals of this subscription at another of the customer's stored cards (same rail), or back at their default card."
              }
            />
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
          <form.Field
            name="paymentMethodId"
            validators={{
              onChange: ({ value }) =>
                value ? undefined : "Pick a stored payment method",
            }}
          >
            {(field) => (
              <div className="grid gap-1.5">
                <Label htmlFor={adminId("subscription-payment-method")}>
                  <AdminMessage id={"Payment method"} />
                </Label>
                <Select
                  value={field.state.value}
                  onValueChange={(value) => field.handleChange(value ?? "")}
                >
                  <SelectTrigger
                    className="w-full"
                    id={adminId("subscription-payment-method")}
                    aria-invalid={field.state.meta.errors.length > 0}
                  >
                    <SelectValue
                      placeholder={adminText("Pick a stored payment method")}
                    />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value={FOLLOW_DEFAULT}>
                      <AdminMessage id={"The customer's default card"} />
                    </SelectItem>
                    {(pms ?? [])
                      .filter((pm) => pm.rail === rail)
                      .map((pm) => (
                        <SelectItem key={pm.id} value={pm.id}>
                          {formatCard(pm.card)} ({pm.rail})
                        </SelectItem>
                      ))}
                  </SelectContent>
                </Select>
                <FormFieldErrors errors={field.state.meta.errors} />
              </div>
            )}
          </form.Field>
          <DialogFooter>
            <form.Subscribe
              selector={(state) =>
                [
                  state.values.paymentMethodId,
                  state.canSubmit,
                  state.isSubmitting,
                ] as const
              }
            >
              {([paymentMethodId, canSubmit, isSubmitting]) => (
                <Button
                  type="submit"
                  disabled={!paymentMethodId || !canSubmit || isSubmitting}
                >
                  {isSubmitting ? "Updating…" : "Update"}
                </Button>
              )}
            </form.Subscribe>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

// ScheduledChangeBadge shows the change waiting for the next renewal: a price
// migration's move or a scheduled downgrade. A change back to the current
// price clears it.
function ScheduledChangeBadge({ change }: { change: ScheduledChange }) {
  const { adminQueries } = useAdminServices()

  const { data: toPrice } = useQuery(adminQueries.price(change.price_id))
  return (
    <Badge className="bg-held-surface text-held">
      {change.source === "migration" ? "migrates" : "changes"}
      <AdminMessage id={" to"} /> {toPrice ? priceAmountLabel(toPrice) : "…"}{" "}
      <AdminMessage id={"at the first renewal from "} />
      {formatDate(change.effective_at)}
    </Badge>
  )
}
