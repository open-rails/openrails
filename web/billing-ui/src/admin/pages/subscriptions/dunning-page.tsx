import { CustomerName } from "#orba/components/customer-name"
import { useAdminServices } from "#orba/context"
import * as React from "react"
import { useNavigate } from "#orba/router"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import type {
  CustomerContact,
  DunningPlanCase,
  SubscriptionDunning,
} from "#orck/wire"

import { CursorPager } from "#orba/components/cursor-pager"
import { DataTable } from "#orba/components/data-table"
import { TypedConfirmDialog } from "#orba/components/typed-confirm-dialog"
import { Badge } from "#orba/components/ui/badge"
import { Button } from "#orba/components/ui/button"
import type { AdminSubscription } from "#orba/lib/api/types"
import { useAdminUpdates } from "#orba/lib/capabilities"
import { useCursorPages } from "#orba/lib/cursor-pages"
import { formatDate, formatNativeAmount } from "#orba/lib/format"
import { dunningPauseDescription, dunningPauseLabel } from "./dunning"

type DunningPlanCaseRow = DunningPlanCase & {
  customer_contact?: CustomerContact | null
}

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
  const next = dunning.paused
    ? ` · ${dunningPauseLabel(dunning.pause_reason)}`
    : !dunning.waiting_for_new_card && dunning.next_retry_at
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
        Stop dunning
      </Button>
      <TypedConfirmDialog
        open={open}
        onOpenChange={setOpen}
        title="Stop dunning?"
        description="No more attempts are made: the subscription ends now as a failed payment and its access ends."
        confirmationWord="STOP"
        actionLabel="Stop dunning"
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
      header: "Customer",
      cell: ({ row }) => (
        <CustomerName contact={row.original.customer_contact} />
      ),
    },
    {
      header: "Attempts",
      cell: ({ row }) =>
        row.original.dunning ? dunningAttempt(row.original.dunning) : "—",
    },
    {
      header: "Next attempt",
      cell: ({ row }) => {
        const d = row.original.dunning
        const scheduledAt = d?.waiting_for_new_card
          ? d.final_retry_at
          : d?.next_retry_at
        if (d?.paused) {
          return (
            <span className="inline-flex flex-wrap items-center gap-1.5 tabular-nums">
              <Badge
                variant="secondary"
                className="bg-held-surface text-held"
                data-testid="dunning-paused-badge"
              >
                {dunningPauseLabel(d.pause_reason)}
              </Badge>
              {scheduledAt && (
                <span className="text-xs text-muted-foreground">
                  {`Scheduled ${formatDate(scheduledAt)}`}
                </span>
              )}
            </span>
          )
        }
        return (
          <span className="text-muted-foreground tabular-nums">
            {formatDate(scheduledAt)}
          </span>
        )
      },
    },
    {
      header: "Last decline",
      cell: ({ row }) => row.original.dunning?.last_failure_reason ?? "—",
    },
    {
      header: "Amount",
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

  const planColumns: ColumnDef<DunningPlanCaseRow, unknown>[] = [
    {
      header: "Customer",
      cell: ({ row }) => (
        <CustomerName contact={row.original.customer_contact} />
      ),
    },
    {
      header: "Last paid",
      cell: ({ row }) => formatDate(row.original.last_paid_at),
    },
    {
      header: "First attempt",
      cell: ({ row }) =>
        row.original.ends_unpaid
          ? "Ends unpaid"
          : row.original.day === null
            ? "—"
            : `Day ${row.original.day + 1}`,
    },
    {
      header: "Status",
      cell: ({ row }) =>
        row.original.awaiting_read ? "Awaiting a read" : "Resumed",
    },
  ]

  const pausedRow = (data?.data ?? []).find((row) => row.dunning?.paused)

  return (
    <div className="flex flex-col gap-4">
      <h1 className="text-2xl font-semibold tracking-tight">Dunning</h1>
      {pausedRow?.dunning?.paused && (
        <p
          role="status"
          data-testid="dunning-paused-banner"
          className="border-held/40 bg-held-surface text-held rounded-md border px-3 py-2 text-sm"
        >
          {dunningPauseDescription(pausedRow.dunning.pause_reason)}
        </p>
      )}
      <h2 className="text-lg font-medium">In dunning</h2>
      <DataTable
        columns={columns}
        data={data?.data ?? []}
        loading={loading}
        onRowClick={(row) => navigate(`/subscriptions/${row.id}`)}
        emptyMessage="No subscription is in dunning."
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
          <h2 className="text-lg font-medium">When collection runs</h2>
          <p className="text-sm text-muted-foreground">
            {plan.data?.attempts_per_day} attempts a day: the resumed backlog in
            the order its first attempts will run. A read decides each overdue
            renewal first; one last paid more than six months ago ends unpaid
            without a charge.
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
