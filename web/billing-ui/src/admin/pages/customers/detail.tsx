import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { STAT_TILES_4 } from "#orck/admin/lib/tile-grids"
import { useAdminContext, useAdminServices } from "#orck/admin/context"
import { HugeiconsIcon } from "@hugeicons/react"
import {
  Add01Icon,
  ArrowLeft01Icon,
  Delete02Icon,
  Refresh01Icon,
} from "@hugeicons/core-free-icons"
import * as React from "react"
import { Link, useNavigate, useParams } from "#orck/admin/router"

import { useForm } from "@tanstack/react-form"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { FormFieldErrors } from "#orck/admin/components/form-field-errors"
import { LinkedTableRow } from "#orck/admin/components/linked-table-row"
import {
  StatusBadge,
  statusLabel,
} from "#orck/admin/components/status-badge"
import { TotalSpent } from "#orck/admin/components/total-spent"
import { Badge } from "#orck/admin/components/ui/badge"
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
  DialogTrigger,
} from "#orck/admin/components/ui/dialog"
import { Input } from "#orck/admin/components/ui/input"
import { Label } from "#orck/admin/components/ui/label"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "#orck/admin/components/ui/select"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orck/admin/components/ui/table"
import {
  customerLabel,
  formatBalanceAmount,
  formatCard,
  formatCardExpiry,
  formatDate,
  formatDay,
  formatMonthly,
  formatNativeAmount,
  railLabel,
  unitScales,
} from "#orck/admin/lib/format"
import type {
  CustomerContact,
} from "#orck/client/generated/wire"

import { DIALOG_FORM } from "#orck/admin/lib/dialog-width"
import { cn } from "#orck/admin/lib/utils"

import { CustomerInvoiceProfileSection } from "./invoice-profile"
import { DefaultCardBadges } from "./default-card-badges"
import { SharedCardNote } from "./shared-cards"
import { CustomerCreditSupportSection } from "./credits"
import { SpendingLimits } from "./spending-limits"
import { CursorPager } from "#orck/admin/components/cursor-pager"
import { useUrlCursor } from "#orck/admin/lib/cursor-pages"
import {
  DEFAULT_GRANT_DURATION,
  GRANT_DURATIONS,
  grantTerm,
  type GrantDuration,
} from "./grant-duration"
import { SubscriptionStatus } from "#orck/admin/pages/subscriptions/status"
import { useAdminUpdates, useCatalogSells } from "#orck/admin/lib/capabilities"
import { useConfirm } from "#orck/admin/lib/confirm"
import { MissingRecord } from "#orck/admin/components/missing-record"

export function CustomerDetailPage() {
  const { text: adminText } = useAdminUI()

  const { host } = useAdminContext()
  const { adminQueries } = useAdminServices()

  const canUpdate = useAdminUpdates()
  const sells = useCatalogSells()
  const { customerId = "" } = useParams()
  const navigate = useNavigate()
  const {
    data: customer,
    isPending: loading,
    error,
  } = useQuery(adminQueries.customer(customerId))

  if (loading)
    return (
      <p className="text-sm text-muted-foreground">
        <AdminMessage id={"Loading…"} />
      </p>
    )
  if (!customer)
    return (
      <MissingRecord
        title="Customer not found"
        error={error}
        back="/customers"
        backLabel="Customers"
      />
    )
  const firstPaid = customer.trust_levels
    .flatMap((t) => (t.first_paid_at ? [t.first_paid_at] : []))
    .sort()[0]

  return (
    <div className="flex min-w-0 flex-col gap-4">
      <div className="flex flex-wrap items-center gap-3">
        <Button
          variant="ghost"
          size="icon"
          onClick={() => navigate(-1)}
          aria-label={adminText("Back")}
        >
          <HugeiconsIcon icon={ArrowLeft01Icon} className="size-4" />
        </Button>
        <div className="min-w-0 flex-1">
          <h1 className="text-2xl font-semibold tracking-tight [overflow-wrap:anywhere]">
            {customerLabel(customer.contact) || adminText("Customer")}
          </h1>
          {customer.contact?.username && customer.contact.email && (
            <p className="text-sm [overflow-wrap:anywhere] text-muted-foreground">
              {customer.contact.email}
            </p>
          )}
          <p className="text-xs [overflow-wrap:anywhere] text-muted-foreground">
            <AdminMessage id={"Customer since "} />
            {formatDate(customer.created_at)}
            {" · "}
            <span className="font-mono">{customer.id}</span>
          </p>
        </div>
        {canUpdate && (
          <div className="flex gap-2 @max-[36rem]/page:w-full">
            <GrantProductAccessDialog customerId={customerId} />
          </div>
        )}
      </div>

      <SharedCardNote customerId={customer.id} />
      <CustomerContactCard contact={customer.contact} />
      {host.userHref && (
        <a className="underline" href={host.userHref(customer.id)}>
          <AdminMessage id={"View user account"} />
        </a>
      )}
      {host.customerPanels?.(customer)}

      <div className={STAT_TILES_4}>
        <Card data-tile="total-spent">
          <CardHeader className="pb-1">
            <CardTitle className="text-xs font-normal text-muted-foreground uppercase">
              <AdminMessage id={"Total spent"} />
            </CardTitle>
          </CardHeader>
          <CardContent>
            <p className="text-lg font-semibold">
              <TotalSpent customer={customer} />
            </p>
            {firstPaid && (
              <p className="text-xs text-muted-foreground">
                <AdminMessage id={"First paid "} />
                {formatDate(firstPaid)}
              </p>
            )}
          </CardContent>
        </Card>
        {/* A balance shows when it holds anything, or the merchant sells
            credit. */}
        {customer.balances
          .filter(
            (b) =>
              sells?.credit ||
              [b.balance_amount, b.pending_amount, b.owed_amount].some(
                (a) => BigInt(a) !== 0n
              )
          )
          .map((b) => (
            <Card key={b.currency}>
              <CardHeader className="pb-1">
                <CardTitle className="text-xs font-normal text-muted-foreground uppercase">
                  {b.currency}
                  <AdminMessage id={" balance"} />
                </CardTitle>
              </CardHeader>
              <CardContent>
                <p className="text-lg font-semibold">
                  {formatBalanceAmount(b.balance_amount, b)}
                </p>
                <p className="text-xs text-muted-foreground">
                  <AdminMessage id={"pending "} />
                  {formatBalanceAmount(b.pending_amount, b)}
                  <AdminMessage id={" · owed"} />{" "}
                  {formatBalanceAmount(b.owed_amount, b)}
                </p>
              </CardContent>
            </Card>
          ))}
      </div>

      <SpendingLimits customer={customer} />

      {customer.balances.some((b) => BigInt(b.owed_amount) > 0n) && (
        <p className="text-sm">
          <Link
            className="underline-offset-2 hover:underline"
            to={`/invoices?customer_id=${customer.id}&origin=usage&overdue=true`}
          >
            <AdminMessage id={"Overdue usage invoices"} />
          </Link>
        </p>
      )}

      {/* Credits serve credit and usage products, the invoice profile usage
          billing: a merchant selling neither sees neither. */}
      {sells?.credit && (
        <CustomerCreditSupportSection
          customerId={customerId}
          currencies={customer.balances.map((balance) => balance.currency)}
          units={unitScales(customer.balances)}
        />
      )}
      {sells?.usage && (
        <CustomerInvoiceProfileSection customerId={customerId} />
      )}

      <div className="grid gap-4 @min-[56rem]/page:grid-cols-3 @min-[56rem]/page:items-start">
        <div className="grid gap-4 @min-[56rem]/page:col-span-2">
          <CustomerSubscriptions customerId={customerId} />
          <CustomerPayments customerId={customerId} />
          <CustomerPaymentMethods customerId={customerId} />
        </div>
        <div className="grid gap-4">
          <CustomerEntitlements customerId={customerId} />
          <CustomerProductAccess customerId={customerId} />
        </div>
      </div>
    </div>
  )
}

function CustomerSubscriptions({ customerId }: { customerId: string }) {
  const { text: adminText } = useAdminUI()
  const { adminQueries } = useAdminServices()

  const pages = useUrlCursor(25, "subscriptions")
  const { data, isFetching } = useQuery(
    adminQueries.customerSubscriptions(customerId, pages.size, pages.cursor)
  )
  const subscriptions = data?.data ?? []
  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-sm">
          <AdminMessage id={"Subscriptions"} />
        </CardTitle>
      </CardHeader>
      <CardContent className="grid gap-3">
        {subscriptions.length === 0 ? (
          <p className="text-sm text-muted-foreground">
            <AdminMessage id={"No subscriptions."} />
          </p>
        ) : (
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                <TableHead className="text-muted-foreground">
                  <AdminMessage id={"Product"} />
                </TableHead>
                <TableHead className="text-muted-foreground">
                  <AdminMessage id={"Status"} />
                </TableHead>
                <TableHead className="text-muted-foreground @max-[36rem]/page:hidden">
                  <AdminMessage id={"Amount"} />
                </TableHead>
                <TableHead className="text-muted-foreground">
                  <AdminMessage id={"Period ends"} />
                </TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {subscriptions.map((s) => (
                <LinkedTableRow key={s.id} to={`/subscriptions/${s.id}`}>
                  <TableCell>
                    <Link
                      className="text-xs underline-offset-2 hover:underline"
                      to={`/subscriptions/${s.id}`}
                    >
                      {s.product?.display_name ??
                        adminText("Unknown product")}
                    </Link>
                  </TableCell>
                  <TableCell>
                    <SubscriptionStatus sub={s} dunning />
                  </TableCell>
                  <TableCell className="tabular-nums @max-[36rem]/page:hidden">
                    {s.terms
                      ? formatMonthly(s.terms)
                      : adminText("Pending provider read")}
                  </TableCell>
                  <TableCell className="tabular-nums @max-[36rem]/page:whitespace-normal">
                    {formatDay(
                      s.state === "ended" ? s.ended_at : s.current_period_ends_at
                    )}
                  </TableCell>
                </LinkedTableRow>
              ))}
            </TableBody>
          </Table>
        )}
        <CursorPager
          pages={pages}
          rows={data?.data?.length ?? 0}
          nextCursor={data?.next_cursor}
          busy={isFetching}
        />
      </CardContent>
    </Card>
  )
}

function CustomerPayments({ customerId }: { customerId: string }) {
  const { text: adminText } = useAdminUI()
  const { adminQueries, invoiceQueries } = useAdminServices()

  const pages = useUrlCursor(25, "payments")
  const { data, isFetching } = useQuery(
    adminQueries.customerPayments(customerId, pages.size, pages.cursor)
  )
  const payments = data?.data ?? []
  // A payment is named by what its invoice bought: its first line.
  const invoiceIds = [
    ...new Set(payments.flatMap((p) => (p.invoice_id ? [p.invoice_id] : []))),
  ]
  const { data: invoices } = useQuery(invoiceQueries.byIds(invoiceIds))
  const bought = new Map(
    (invoices?.data ?? []).map((o) => [o.id, o.lines[0]?.description])
  )
  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-sm">
          <AdminMessage id={"Payments"} />
        </CardTitle>
      </CardHeader>
      <CardContent className="grid gap-3">
        {payments.length === 0 ? (
          <p className="text-sm text-muted-foreground">
            <AdminMessage id={"No payments."} />
          </p>
        ) : (
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                <TableHead className="text-muted-foreground">
                  <AdminMessage id={"Payment"} />
                </TableHead>
                <TableHead className="text-muted-foreground">
                  <AdminMessage id={"Status"} />
                </TableHead>
                <TableHead className="text-muted-foreground">
                  <AdminMessage id={"Amount"} />
                </TableHead>
                <TableHead className="text-muted-foreground @max-[36rem]/page:hidden">
                  <AdminMessage id={"Kind"} />
                </TableHead>
                <TableHead className="text-muted-foreground @max-[36rem]/page:hidden">
                  <AdminMessage id={"Rail"} />
                </TableHead>
                <TableHead className="text-muted-foreground @max-[36rem]/page:hidden">
                  <AdminMessage id={"Purchased"} />
                </TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {payments.map((p) => (
                <LinkedTableRow key={p.id} to={`/payments/${p.id}`}>
                  <TableCell>
                    <Link
                      className="text-xs underline-offset-2 hover:underline"
                      to={`/payments/${p.id}`}
                    >
                      {(p.invoice_id && bought.get(p.invoice_id)) ||
                        adminText(statusLabel(p.kind))}
                    </Link>
                  </TableCell>
                  <TableCell>
                    <StatusBadge status={p.status} />
                  </TableCell>
                  <TableCell className="tabular-nums">
                    {formatNativeAmount(p.amount, p.currency)}
                  </TableCell>
                  <TableCell className="@max-[36rem]/page:hidden">
                    {adminText(statusLabel(p.kind))}
                  </TableCell>
                  <TableCell className="@max-[36rem]/page:hidden">
                    {p.rail ? railLabel(p.rail) : statusLabel(p.channel)}
                  </TableCell>
                  <TableCell className="tabular-nums @max-[36rem]/page:hidden">
                    {formatDate(p.created_at)}
                  </TableCell>
                </LinkedTableRow>
              ))}
            </TableBody>
          </Table>
        )}
        <CursorPager
          pages={pages}
          rows={data?.data?.length ?? 0}
          nextCursor={data?.next_cursor}
          busy={isFetching}
        />
      </CardContent>
    </Card>
  )
}

function CustomerPaymentMethods({ customerId }: { customerId: string }) {
  const {
    adminQueries,
    queryKeys,
    deleteCustomerPaymentMethod,
    toast,
    toastApiError,
  } = useAdminServices()
  const { text: adminText } = useAdminUI()
  const canUpdate = useAdminUpdates()
  const confirm = useConfirm()

  const queryClient = useQueryClient()
  const remove = useMutation({
    mutationFn: (id: string) => deleteCustomerPaymentMethod(customerId, id),
    onSuccess: () =>
      queryClient.invalidateQueries({
        queryKey: [...queryKeys.customer(customerId), "payment-methods"],
      }),
    onError: (error) => toastApiError(error, "Remove payment method"),
  })
  const pages = useUrlCursor(25, "cards")
  const { data, isFetching } = useQuery(
    adminQueries.customerPaymentMethodsPage(
      customerId,
      pages.size,
      pages.cursor
    )
  )
  const methods = data?.data ?? []
  // A subscription its provider bills keeps its card there: OpenRails holds
  // it once the provider's read brings it.
  const { data: subscriptions } = useQuery(
    adminQueries.customerSubscriptions(customerId, 25, "")
  )
  const providerBilled = (subscriptions?.data ?? []).some(
    (s) => s.collection_policy !== "engine" && s.status !== "canceled"
  )
  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-sm">
          <AdminMessage id={"Payment methods"} />
        </CardTitle>
        <Button
          variant="ghost"
          size="sm"
          disabled={isFetching}
          onClick={async () => {
            await queryClient.invalidateQueries({
              queryKey: [...queryKeys.customer(customerId), "payment-methods"],
            })
            toast.success(adminText("Payment methods are up to date"))
          }}
        >
          <HugeiconsIcon
            icon={Refresh01Icon}
            className={cn("size-3.5", isFetching && "animate-spin")}
          />
          {adminText(isFetching ? "Refreshing…" : "Refresh payment methods")}
        </Button>
      </CardHeader>
      <CardContent className="grid gap-3">
        {methods.length === 0 ? (
          <p className="text-sm text-muted-foreground">
            <AdminMessage
              id={
                providerBilled
                  ? "Card pending the provider's read: its provider holds it, and OpenRails shows it once read."
                  : "No payment methods on file."
              }
            />
          </p>
        ) : (
          <div className="flex flex-wrap gap-3">
            {methods.map((pm) => (
              <div key={pm.id} className="rounded-md border p-3 text-sm">
                <p className="font-medium">{formatCard(pm.card)}</p>
                <p className="text-xs text-muted-foreground">
                  {railLabel(pm.rail)}
                  <AdminMessage id={" · exp "} />
                  {formatCardExpiry(pm.card)}
                </p>
                <DefaultCardBadges currencies={pm.default_currencies ?? []} />
                {canUpdate && pm.rail === "nmi" && pm.status !== "removed" && (
                  <Button
                    size="sm"
                    variant="outline"
                    className="mt-2"
                    disabled={remove.isPending}
                    onClick={async () => {
                      if (
                        await confirm({
                          title: "Remove this saved card?",
                          description:
                            "The vault will remove the card once no active subscription or payment uses it. Transaction history remains.",
                          confirmLabel: "Remove saved card",
                        })
                      )
                        remove.mutate(pm.id)
                    }}
                  >
                    Remove saved card
                  </Button>
                )}
                {pm.health.expiry_status &&
                  pm.health.expiry_status !== "valid" && (
                    <Badge
                      variant="secondary"
                      className="bg-held-surface text-held mt-1"
                    >
                      {adminText(statusLabel(pm.health.expiry_status))}
                    </Badge>
                  )}
              </div>
            ))}
          </div>
        )}
        <CursorPager
          pages={pages}
          rows={data?.data?.length ?? 0}
          nextCursor={data?.next_cursor}
          busy={isFetching}
        />
      </CardContent>
    </Card>
  )
}

function CustomerEntitlements({ customerId }: { customerId: string }) {
  const { adminQueries } = useAdminServices()

  const pages = useUrlCursor(25, "entitlements")
  const { data, isFetching } = useQuery(
    adminQueries.customerEntitlements(customerId, pages.size, pages.cursor)
  )
  const keys = data?.data ?? []
  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-sm">
          <AdminMessage id={"Entitlements"} />
        </CardTitle>
      </CardHeader>
      <CardContent className="grid gap-3">
        <p className="text-xs text-muted-foreground">
          <AdminMessage
            id={"The keys of the products this customer holds now."}
          />
        </p>
        {keys.length === 0 ? (
          <p className="text-sm text-muted-foreground">
            <AdminMessage id={"No entitlements."} />
          </p>
        ) : (
          <div className="flex flex-wrap gap-2">
            {keys.map((e) => (
              <Badge key={e.entitlement} variant="secondary">
                {e.entitlement}
              </Badge>
            ))}
          </div>
        )}
        <CursorPager
          pages={pages}
          rows={data?.data?.length ?? 0}
          nextCursor={data?.next_cursor}
          busy={isFetching}
        />
      </CardContent>
    </Card>
  )
}

function CustomerProductAccess({ customerId }: { customerId: string }) {
  const { text: adminText } = useAdminUI()

  const { adminQueries } = useAdminServices()

  const canUpdate = useAdminUpdates()
  const pages = useUrlCursor(25, "access")
  const { data, isFetching } = useQuery(
    adminQueries.customerProductAccess(customerId, pages.size, pages.cursor)
  )
  const grants = data?.data ?? []
  // Access a subscription holds while its provider has not confirmed it is
  // kept, never cut: it reads as held.
  const { data: subscriptions } = useQuery(
    adminQueries.customerSubscriptions(customerId, 25, "")
  )
  const unconfirmed = new Set(
    (subscriptions?.data ?? [])
      .filter((s) => s.status === "unverified")
      .map((s) => s.id)
  )
  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-sm">
          <AdminMessage id={"Product access"} />
        </CardTitle>
      </CardHeader>
      <CardContent className="grid gap-3">
        {grants.length === 0 ? (
          <p className="text-sm text-muted-foreground">
            <AdminMessage id={"No product access."} />
          </p>
        ) : (
          <div className="grid gap-4">
            {grants.map((g) => (
              <div key={g.id} className="flex min-w-0 items-start gap-3">
                <div className="min-w-0 flex-1">
                  <div className="flex min-w-0 items-center gap-2">
                    <p className="truncate text-sm font-medium">
                      {g.product_name || adminText("Unknown product")}
                    </p>
                    {g.status === "active" &&
                    unconfirmed.has(g.source_id) ? (
                      <Badge
                        variant="secondary"
                        className="bg-held-surface text-held"
                        data-access-held=""
                      >
                        {adminText("Held while the provider confirms")}
                      </Badge>
                    ) : (
                      <StatusBadge status={g.status} />
                    )}
                  </div>
                  <p className="mt-1 text-xs text-muted-foreground">
                    {accessSource(g, adminText)}
                  </p>
                  <p className="text-xs text-muted-foreground tabular-nums">
                    {`From ${formatDate(g.starts_at)}`}
                    {" · "}
                    {g.ends_at
                      ? `Ends ${formatDate(g.ends_at)}`
                      : "No end date"}
                  </p>
                </div>
                {canUpdate && (
                  <RevokeProductAccessButton
                    customerId={customerId}
                    grantId={g.id}
                    label={adminText("Revoke product access")}
                  />
                )}
              </div>
            ))}
          </div>
        )}
        <CursorPager
          pages={pages}
          rows={data?.data?.length ?? 0}
          nextCursor={data?.next_cursor}
          busy={isFetching}
        />
      </CardContent>
    </Card>
  )
}

// accessSource says in words what an access window comes from.
function accessSource(
  g: { source_type: string; grant_reason?: string | null; note?: string | null },
  text: (message: string) => string
): string {
  switch (g.source_type) {
    case "subscription":
      return text("Subscription")
    case "grace":
      return text("Renewal grace")
    case "purchase":
      return text("Purchase")
    default: {
      const reasons: Record<string, string> = {
        comp: "Complimentary",
        staff: "Granted by staff",
        import: "Imported",
        migration: "Carried over",
      }
      const why = reasons[g.grant_reason ?? "staff"] ?? "Granted by staff"
      return g.note ? `${text(why)}: ${g.note}` : text(why)
    }
  }
}

function RevokeProductAccessButton({
  customerId,
  grantId,
  label,
}: {
  customerId: string
  grantId: string
  label: string
}) {
  const { toast, toastApiError, adminMutations } = useAdminServices()

  const { id: adminId } = useAdminUI()

  const queryClient = useQueryClient()
  const revoke = useMutation(
    adminMutations.revokeCustomerProductAccess(queryClient, customerId)
  )
  const [open, setOpen] = React.useState(false)
  const [reason, setReason] = React.useState("")

  return (
    <Dialog open={open} onOpenChange={setOpen}>
      <DialogTrigger
        render={
          <Button variant="ghost" size="icon" aria-label={label}>
            <HugeiconsIcon
              icon={Delete02Icon}
              className="size-4 text-destructive"
            />
          </Button>
        }
      />
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>
            <AdminMessage id={"Take the product back"} />
          </DialogTitle>
          <DialogDescription>
            <AdminMessage
              id={
                "The customer loses its entitlements now. The grant stays on record with your reason."
              }
            />
          </DialogDescription>
        </DialogHeader>
        <div className="flex flex-col gap-1.5">
          <Label htmlFor={adminId("revoke-access-reason")}>
            <AdminMessage id={"Reason"} />
          </Label>
          <Input
            id={adminId("revoke-access-reason")}
            value={reason}
            onChange={(e) => setReason(e.target.value)}
            maxLength={500}
          />
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={() => setOpen(false)}>
            <AdminMessage id={"Cancel"} />
          </Button>
          <Button
            variant="destructive"
            disabled={!reason.trim() || revoke.isPending}
            onClick={async () => {
              try {
                await revoke.mutateAsync({ grantId, reason: reason.trim() })
                toast.success("Product access revoked")
                setOpen(false)
              } catch (err) {
                toastApiError(err, label)
              }
            }}
          >
            {revoke.isPending ? "Revoking…" : "Revoke"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

export function GrantProductAccessDialog({
  customerId,
}: {
  customerId: string
}) {
  const { toast, toastApiError, adminMutations, adminQueries } =
    useAdminServices()

  const { id: adminId, text: adminText } = useAdminUI()

  const [open, setOpen] = React.useState(false)
  const queryClient = useQueryClient()
  const grant = useMutation(
    adminMutations.grantCustomerProductAccess(queryClient, customerId)
  )
  const { data: products } = useQuery({
    ...adminQueries.allProducts(),
    enabled: open,
  })
  const form = useForm({
    defaultValues: {
      productId: "",
      duration: DEFAULT_GRANT_DURATION as GrantDuration,
      until: "",
      note: "",
    },
    onSubmit: async ({ value }) => {
      const term = grantTerm(value.duration, value.until)
      if (!term) return
      try {
        await grant.mutateAsync({
          productId: value.productId,
          ...term,
          note: value.note.trim() || undefined,
        })
        toast.success("Product access granted")
        handleOpenChange(false)
      } catch (err) {
        toastApiError(err, "Grant product access")
      }
    },
  })

  const handleOpenChange = (next: boolean) => {
    setOpen(next)
    if (!next) {
      form.reset()
      grant.reset()
    }
  }

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogTrigger
        render={
          <Button variant="outline" size="sm">
            <HugeiconsIcon icon={Add01Icon} className="size-4" />
            <AdminMessage id={" Product access"} />
          </Button>
        }
      />
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>
            <AdminMessage id={"Grant product access"} />
          </DialogTitle>
          <DialogDescription>
            <AdminMessage
              id={
                "Give this customer one of your products without a payment. They hold its keys while the grant lasts, including keys you add to the product later."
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
          <div className="grid gap-3">
            <form.Field
              name="productId"
              validators={{
                onChange: ({ value }) => (value ? undefined : "Pick a product"),
              }}
            >
              {(field) => (
                <div className="grid gap-1.5">
                  <Label htmlFor={adminId("pa-product")}>
                    <AdminMessage id={"Product"} />
                  </Label>
                  <Select
                    value={field.state.value}
                    onValueChange={(value) => field.handleChange(value ?? "")}
                  >
                    <SelectTrigger
                      className="w-full"
                      id={adminId("pa-product")}
                      aria-invalid={field.state.meta.errors.length > 0}
                    >
                      <SelectValue placeholder={adminText("Pick a product")} />
                    </SelectTrigger>
                    <SelectContent>
                      {(products?.data ?? []).map((p) => (
                        <SelectItem key={p.id} value={p.id}>
                          {p.display_name} ({p.key})
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                  <FormFieldErrors errors={field.state.meta.errors} />
                </div>
              )}
            </form.Field>
            <form.Field name="duration">
              {(field) => (
                <div className="grid gap-1.5">
                  <Label htmlFor={adminId("pa-duration")}>
                    <AdminMessage id={"How long it lasts"} />
                  </Label>
                  <p className="text-[13px] text-muted-foreground">
                    <AdminMessage
                      id={"Days are added after any access they already have."}
                    />
                  </p>
                  <Select
                    items={GRANT_DURATIONS.map((d) => ({
                      value: d.value,
                      label: d.label,
                    }))}
                    value={field.state.value}
                    onValueChange={(value) => {
                      if (value) field.handleChange(value as GrantDuration)
                    }}
                  >
                    <SelectTrigger
                      className="w-full"
                      id={adminId("pa-duration")}
                    >
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      {GRANT_DURATIONS.map((d) => (
                        <SelectItem key={d.value} value={d.value}>
                          {d.label}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                </div>
              )}
            </form.Field>
            <form.Subscribe selector={(state) => state.values.duration}>
              {(duration) =>
                duration === "until" ? (
                  <form.Field
                    name="until"
                    validators={{
                      onChange: ({ value }) =>
                        grantTerm("until", value)
                          ? undefined
                          : "Pick today or a later date",
                    }}
                  >
                    {(field) => (
                      <div className="grid gap-1.5">
                        <Label htmlFor={adminId("pa-until")}>
                          <AdminMessage id={"Last day (UTC)"} />
                        </Label>
                        <Input
                          id={adminId("pa-until")}
                          type="date"
                          min={new Date().toISOString().slice(0, 10)}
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
                ) : null
              }
            </form.Subscribe>
            <form.Field name="note">
              {(field) => (
                <div className="grid gap-1.5">
                  <Label htmlFor={adminId("pa-note")}>
                    <AdminMessage id={"Note"} />
                  </Label>
                  <Input
                    id={adminId("pa-note")}
                    value={field.state.value}
                    onBlur={field.handleBlur}
                    onChange={(event) => field.handleChange(event.target.value)}
                    placeholder={adminText("Why it was granted")}
                  />
                </div>
              )}
            </form.Field>
          </div>
          <DialogFooter>
            <form.Subscribe
              selector={(state) =>
                [
                  state.values.productId,
                  state.canSubmit,
                  state.isSubmitting,
                  grantTerm(state.values.duration, state.values.until) !== null,
                ] as const
              }
            >
              {([productId, canSubmit, isSubmitting, termValid]) => (
                <>
                  <Button
                    type="button"
                    variant="outline"
                    disabled={isSubmitting}
                    onClick={() => handleOpenChange(false)}
                  >
                    <AdminMessage id={"Cancel"} />
                  </Button>
                  <Button
                    type="submit"
                    disabled={
                      !productId || !canSubmit || isSubmitting || !termValid
                    }
                  >
                    {isSubmitting ? "Granting…" : "Grant access"}
                  </Button>
                </>
              )}
            </form.Subscribe>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

// CustomerContactCard is who the customer is, from the merchant's directory:
// read live, or the copy its SCIM provisioning keeps.
function CustomerContactCard({ contact }: { contact: CustomerContact | null }) {
  const { text: adminText } = useAdminUI()
  return (
    <Card>
      <CardHeader className="pb-1">
        <CardTitle className="text-sm">
          <AdminMessage id={"Contact"} />
        </CardTitle>
      </CardHeader>
      <CardContent className="text-sm">
        {!contact ? (
          <p className="text-muted-foreground">
            <AdminMessage
              id={"Your directory holds no contact for this customer."}
            />
          </p>
        ) : (
          <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1">
            <dt className="text-muted-foreground">
              <AdminMessage id={"Email"} />
            </dt>
            <dd className="truncate">{contact.email ?? "—"}</dd>
            <dt className="text-muted-foreground">
              <AdminMessage id={"Name"} />
            </dt>
            <dd className="truncate">{contact.name ?? "—"}</dd>
            <dt className="text-muted-foreground">
              <AdminMessage id={"Username"} />
            </dt>
            <dd className="truncate">{contact.username ?? "—"}</dd>
            {contact.active !== null && (
              <>
                <dt className="text-muted-foreground">
                  <AdminMessage id={"Directory"} />
                </dt>
                <dd>
                  <Badge variant={contact.active ? "secondary" : "outline"}>
                    {contact.active ? "Active" : "Deactivated"}
                  </Badge>
                </dd>
              </>
            )}
            <dt className="text-muted-foreground">
              <AdminMessage id={"Last updated"} />
            </dt>
            <dd className="tabular-nums">
              {contact.synced_at
                ? formatDate(contact.synced_at)
                : adminText("Current, read from your directory")}
            </dd>
          </dl>
        )}
      </CardContent>
    </Card>
  )
}
