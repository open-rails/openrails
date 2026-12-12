import { HugeiconsIcon } from "@hugeicons/react"
import { Refresh01Icon } from "@hugeicons/core-free-icons"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { CursorPager } from "#orba/components/cursor-pager"
import { LinkedTableRow } from "#orba/components/linked-table-row"
import { StatusBadge, statusLabel } from "#orba/components/status-badge"
import { Badge } from "#orba/components/ui/badge"
import { Button } from "#orba/components/ui/button"
import {
  Card,
  CardContent,
  CardHeader,
  CardTitle,
} from "#orba/components/ui/card"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orba/components/ui/table"
import { useAdminServices } from "#orba/context"
import { useAdminUpdates, useMerchantConfig } from "#orba/lib/capabilities"
import { useConfirm } from "#orba/lib/confirm"
import { useUrlCursor } from "#orba/lib/cursor-pages"
import {
  formatCard,
  formatCardExpiry,
  formatDate,
  formatDay,
  formatMonthly,
  formatNativeAmount,
  railLabel,
} from "#orba/lib/format"
import { cn } from "#orba/lib/utils"
import { SubscriptionStatus } from "#orba/pages/subscriptions/status"
import { Link } from "#orba/router"

import { DefaultCardBadge } from "./default-card-badge"

export function CustomerSubscriptions({ customerId }: { customerId: string }) {
  const { adminQueries } = useAdminServices()

  const pages = useUrlCursor(25, "subscriptions")
  const { data, isFetching } = useQuery(
    adminQueries.customerSubscriptions(customerId, pages.size, pages.cursor)
  )
  const subscriptions = data?.data ?? []
  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-sm">Subscriptions</CardTitle>
      </CardHeader>
      <CardContent className="grid gap-3">
        {subscriptions.length === 0 ? (
          <p className="text-sm text-muted-foreground">No subscriptions.</p>
        ) : (
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                <TableHead className="text-muted-foreground">Product</TableHead>
                <TableHead className="text-muted-foreground">Status</TableHead>
                <TableHead className="text-muted-foreground @max-[36rem]/page:hidden">
                  Amount
                </TableHead>
                <TableHead className="text-muted-foreground">
                  Period ends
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
                      {s.product?.display_name ?? "Unknown product"}
                    </Link>
                  </TableCell>
                  <TableCell>
                    <SubscriptionStatus sub={s} dunning />
                  </TableCell>
                  <TableCell className="tabular-nums @max-[36rem]/page:hidden">
                    {s.terms
                      ? formatMonthly(s.terms)
                      : s.status === "ended" ||
                          !s.rail_subscription_id ||
                          Boolean(s.provider_schedule?.observed_at)
                        ? "—"
                        : "Pending provider read"}
                  </TableCell>
                  <TableCell className="tabular-nums @max-[36rem]/page:whitespace-normal">
                    {formatDay(
                      s.status === "ended"
                        ? s.ended_at
                        : (s.current_period_ends_at ??
                            s.provider_schedule?.next_billing_at ??
                            null)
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

export function CustomerPayments({ customerId }: { customerId: string }) {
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
        <CardTitle className="text-sm">Payments</CardTitle>
      </CardHeader>
      <CardContent className="grid gap-3">
        {payments.length === 0 ? (
          <p className="text-sm text-muted-foreground">No payments.</p>
        ) : (
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                <TableHead className="text-muted-foreground">Payment</TableHead>
                <TableHead className="text-muted-foreground">Status</TableHead>
                <TableHead className="text-muted-foreground">Amount</TableHead>
                <TableHead className="text-muted-foreground @max-[36rem]/page:hidden">
                  Kind
                </TableHead>
                <TableHead className="text-muted-foreground @max-[36rem]/page:hidden">
                  Rail
                </TableHead>
                <TableHead className="text-muted-foreground @max-[36rem]/page:hidden">
                  Purchased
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
                        statusLabel(p.kind)}
                    </Link>
                  </TableCell>
                  <TableCell>
                    <StatusBadge status={p.status} />
                  </TableCell>
                  <TableCell className="tabular-nums">
                    {formatNativeAmount(p.amount, p.currency)}
                  </TableCell>
                  <TableCell className="@max-[36rem]/page:hidden">
                    {statusLabel(p.kind)}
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

export function CustomerPaymentMethods({ customerId }: { customerId: string }) {
  const {
    adminQueries,
    queryKeys,
    deleteCustomerPaymentMethod,
    toastApiError,
  } = useAdminServices()
  const canUpdate = useAdminUpdates()
  const canReadConfig = useMerchantConfig()
  const confirm = useConfirm()
  const { data: controls } = useQuery({
    ...adminQueries.merchantControls(),
    enabled: canUpdate && canReadConfig,
  })
  const isReadOnly = controls?.writes === "readonly"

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
  const { data, isFetching, refetch } = useQuery(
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
    (s) => s.collection_policy !== "engine" && s.status !== "ended"
  )
  return (
    <Card>
      <CardHeader className="flex flex-row items-center justify-between gap-2">
        <CardTitle className="text-sm">Payment methods</CardTitle>
        <Button
          variant="ghost"
          size="sm"
          disabled={isFetching}
          onClick={() => void refetch()}
        >
          <HugeiconsIcon
            icon={Refresh01Icon}
            className={cn("size-3.5", isFetching && "animate-spin")}
          />
          {isFetching ? "Reloading…" : "Reload"}
        </Button>
      </CardHeader>
      <CardContent className="grid gap-3">
        {methods.length === 0 ? (
          <p className="text-sm text-muted-foreground">
            {providerBilled
              ? "Card pending the provider's read: its provider holds it, and OpenRails shows it once read."
              : "No payment methods on file."}
          </p>
        ) : (
          <div className="flex flex-wrap gap-3">
            {methods.map((pm) => (
              <div key={pm.id} className="rounded-md border p-3 text-sm">
                <p className="font-medium">{formatCard(pm.card)}</p>
                <p className="text-xs text-muted-foreground">
                  {railLabel(pm.rail)} · exp {formatCardExpiry(pm.card)}
                </p>
                {pm.default && <DefaultCardBadge />}
                {pm.sync_status && pm.sync_status !== "verified" && (
                  <div className="mt-1">
                    <StatusBadge status={pm.sync_status} />
                  </div>
                )}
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
                          description: isReadOnly ? (
                            <span className="flex flex-col gap-2">
                              <span>
                                The vault will remove the card once no active
                                subscription or payment uses it. Transaction
                                history remains.
                              </span>
                              <span
                                role="status"
                                data-testid="remove-card-readonly-warning"
                                className="border-held/40 bg-held-surface text-held block rounded-md border px-3 py-2 text-xs"
                              >
                                This merchant is in read-only mode: removing a
                                saved card from the payment provider vault is
                                held or refused until provider writes are
                                enabled.
                              </span>
                            </span>
                          ) : (
                            "The vault will remove the card once no active subscription or payment uses it. Transaction history remains."
                          ),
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
                      {statusLabel(pm.health.expiry_status)}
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
