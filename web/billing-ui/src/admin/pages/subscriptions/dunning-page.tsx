import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { CustomerName } from "#orck/admin/components/customer-name"
import { useAdminServices } from "#orck/admin/context"
import * as React from "react"
import { useNavigate } from "#orck/admin/router"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import type {
  DunningPlanCase,
  SubscriptionDunning,
} from "#orck/client/generated/wire"

import { CursorPager } from "#orck/admin/components/cursor-pager"
import { DataTable } from "#orck/admin/components/data-table"
import { TypedConfirmDialog } from "#orck/admin/components/typed-confirm-dialog"
import { Button } from "#orck/admin/components/ui/button"
import type { AdminSubscription } from "#orck/admin/lib/api/types"
import { useAdminUpdates } from "#orck/admin/lib/capabilities"
import { useCursorPages } from "#orck/admin/lib/cursor-pages"
import {
  formatDate,
  formatNativeAmount,
  shortId,
} from "#orck/admin/lib/format"

// dunningAttempt is a case's progress: attempt k of n while OpenRails
// retries, else what it waits for.
export function dunningAttempt(d: SubscriptionDunning): string {
  if (d.waiting_for_new_card)
    return `${d.attempts} declined · needs a new card by ${formatDate(d.final_retry_at)}`
  if (d.retries_left === null)
    return `${d.attempts} declined · provider retries`
  return `attempt ${d.attempts} of ${d.attempts + d.retries_left}`
}

// dunningAmountDue is the renewal a case collects, "—" when its price is
// unknown.
export function dunningAmountDue(d: SubscriptionDunning): string {
  return d.amount !== null && d.currency
    ? formatNativeAmount(d.amount, d.currency)
    : "—"
}

// DunningSummary is one case in a line: attempt k of n, its next attempt and
// the amount due.
export function DunningSummary({ dunning }: { dunning: SubscriptionDunning }) {
  const next =
    !dunning.waiting_for_new_card && dunning.next_retry_at
      ? ` · next ${formatDate(dunning.next_retry_at)}`
      : ""
  return (
    <span className="tabular-nums">
      {dunningAttempt(dunning)}
      {next} · {dunningAmountDue(dunning)}
      {dunning.resumed ? " · resumed" : ""}
    </span>
  )
}

// StopDunningButton ends a dunning case now as a payment that failed: access
// ends; the provider's stop waits while destructive actions are disarmed.
export function StopDunningButton({
  id,
  customerId,
}: {
  id: string
  customerId?: string
}) {
  const { toast, toastApiError, adminMutations } = useAdminServices()
  const { text: adminText } = useAdminUI()
  const [open, setOpen] = React.useState(false)
  const queryClient = useQueryClient()
  const stop = useMutation(
    adminMutations.cancelSubscription(queryClient, id, customerId)
  )
  return (
    <>
      <Button
        variant="outline"
        size="sm"
        onClick={(event) => {
          event.stopPropagation()
          setOpen(true)
        }}
      >
        <AdminMessage id={"Stop dunning"} />
      </Button>
      <TypedConfirmDialog
        open={open}
        onOpenChange={setOpen}
        title={adminText("Stop dunning?")}
        description={adminText(
          "No more attempts are made: the subscription ends now as a failed payment and its access ends."
        )}
        confirmationWord="STOP"
        actionLabel={adminText("Stop dunning")}
        onConfirm={async () => {
          try {
            await stop.mutateAsync({
              reason: "dunning stopped by staff",
              revokeAccess: true,
              stopDunning: true,
            })
            toast.success("Dunning stopped")
          } catch (err) {
            toastApiError(err, "Stop dunning")
            throw err
          }
        }}
      />
    </>
  )
}

// DunningPage lists every subscription in dunning, and the resumed backlog as
// the merchant's daily budget will take it once collection runs.
export function DunningPage() {
  const { adminQueries } = useAdminServices()
  const { text: adminText } = useAdminUI()
  const navigate = useNavigate()
  const canUpdate = useAdminUpdates()
  const filters = { dunning: "true" }
  const pages = useCursorPages("dunning")
  const {
    data,
    isPending: loading,
    isFetching,
    error,
    refetch,
  } = useQuery(adminQueries.subscriptions(filters, pages.size, pages.cursor))
  const plan = useQuery(adminQueries.dunningPlan())

  const columns: ColumnDef<AdminSubscription, unknown>[] = [
    {
      header: adminText("Customer"),
      cell: ({ row }) => (
        <CustomerName contact={row.original.customer_contact} />
      ),
    },
    {
      header: adminText("Attempts"),
      cell: ({ row }) =>
        row.original.dunning ? dunningAttempt(row.original.dunning) : "—",
    },
    {
      header: adminText("Next attempt"),
      cell: ({ row }) => (
        <span className="text-muted-foreground tabular-nums">
          {formatDate(
            row.original.dunning?.waiting_for_new_card
              ? row.original.dunning.final_retry_at
              : row.original.dunning?.next_retry_at
          )}
        </span>
      ),
    },
    {
      header: adminText("Last decline"),
      cell: ({ row }) => row.original.dunning?.last_failure_reason ?? "—",
    },
    {
      header: adminText("Amount"),
      cell: ({ row }) =>
        row.original.dunning ? dunningAmountDue(row.original.dunning) : "—",
    },
    {
      header: "",
      id: "stop",
      cell: ({ row }) =>
        canUpdate ? (
          <StopDunningButton
            id={row.original.id}
            customerId={row.original.customer_id}
          />
        ) : null,
    },
  ]

  const planColumns: ColumnDef<DunningPlanCase, unknown>[] = [
    {
      header: adminText("Customer"),
      cell: ({ row }) => shortId(row.original.customer_id, 13),
    },
    {
      header: adminText("Last paid"),
      cell: ({ row }) => formatDate(row.original.last_paid_at),
    },
    {
      header: adminText("First attempt"),
      cell: ({ row }) =>
        row.original.ends_unpaid
          ? adminText("Ends unpaid")
          : row.original.day === null
            ? "—"
            : `${adminText("Day ")}${row.original.day + 1}`,
    },
    {
      header: adminText("Status"),
      cell: ({ row }) =>
        row.original.awaiting_read
          ? adminText("Awaiting a read")
          : adminText("Resumed"),
    },
  ]

  return (
    <div className="flex flex-col gap-4">
      <h1 className="text-2xl font-semibold tracking-tight">
        <AdminMessage id={"Dunning"} />
      </h1>
      <h2 className="text-lg font-medium">
        <AdminMessage id={"In dunning"} />
      </h2>
      <DataTable
        columns={columns}
        data={data?.data ?? []}
        loading={loading}
        onRowClick={(row) => navigate(`/subscriptions/${row.id}`)}
        emptyMessage={adminText("No subscription is in dunning.")}
        error={error}
        onRetry={() => void refetch()}
      />
      <CursorPager
        pages={pages}
        rows={data?.data?.length ?? 0}
        nextCursor={data?.next_cursor}
        busy={isFetching}
      />
      {(plan.data?.cases.length ?? 0) > 0 && (
        <>
          <h2 className="text-lg font-medium">
            <AdminMessage id={"When collection runs"} />
          </h2>
          <p className="text-sm text-muted-foreground">
            {plan.data?.attempts_per_day}{" "}
            {adminText(
              "attempts a day: the resumed backlog in the order its first attempts will run. A read decides each overdue renewal first; one last paid more than six months ago ends unpaid without a charge."
            )}
          </p>
          <DataTable
            columns={planColumns}
            data={plan.data?.cases ?? []}
            loading={plan.isPending}
            onRowClick={(row) =>
              navigate(`/subscriptions/${row.subscription_id}`)
            }
          />
        </>
      )}
    </div>
  )
}
