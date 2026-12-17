import { CustomerName } from "#orba/components/customer-name"
import { useAdminServices } from "#orba/context"
import { HugeiconsIcon } from "@hugeicons/react"
import {
  ArrowLeft01Icon,
  ArrowLeftDoubleIcon,
  ArrowRight01Icon,
} from "@hugeicons/core-free-icons"
import * as React from "react"
import { useNavigate } from "#orba/router"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import type {
  CurrencyAmount,
  CustomerContact,
  DunningPlanCase,
  DunningSummary as DunningSummaryData,
  SubscriptionDunning,
} from "#orck/wire"

import { CursorPager } from "#orba/components/cursor-pager"
import { DataTable } from "#orba/components/data-table"
import { statusLabel } from "#orba/components/status-badge"
import { TypedConfirmDialog } from "#orba/components/typed-confirm-dialog"
import { Button } from "#orba/components/ui/button"
import {
  Card,
  CardContent,
  CardHeader,
  CardTitle,
} from "#orba/components/ui/card"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "#orba/components/ui/select"
import { Tabs, TabsList, TabsTrigger } from "#orba/components/ui/tabs"
import type { AdminSubscription } from "#orba/lib/api/types"
import { useAdminUpdates, useMerchantConfig } from "#orba/lib/capabilities"
import { useCursorPages } from "#orba/lib/cursor-pages"
import {
  addDecimals,
  formatDate,
  formatNativeAmount,
  isPositiveDecimal,
  subDecimals,
} from "#orba/lib/format"
import {
  dunningAgeBucketLabel,
  dunningAttempt,
  dunningPauseDescription,
  dunningPauseLabel,
  formatMRRTotals,
} from "./dunning"

export { dunningAttempt }

type DunningPlanCaseRow = DunningPlanCase & {
  customer_contact?: CustomerContact | null
}

const PLAN_PAGE_SIZES = [25, 50, 100]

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
  const { toast, toastApiError, adminMutations, adminQueries } =
    useAdminServices()
  const canReadConfig = useMerchantConfig()
  const [open, setOpen] = React.useState(false)
  const queryClient = useQueryClient()
  const stop = useMutation(
    adminMutations.cancelSubscription(queryClient, id, customerId)
  )
  const { data: controls } = useQuery({
    ...adminQueries.merchantControls(),
    enabled: open && canReadConfig,
  })
  const providerHeld =
    controls?.writes === "readonly" || controls?.destructive_armed === false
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
      >
        {providerHeld && (
          <p
            role="status"
            data-testid="stop-dunning-posture-warning"
            className="border-held/40 bg-held-surface text-held rounded-md border px-3 py-2 text-xs"
          >
            {controls?.writes === "readonly"
              ? "This merchant is in read-only mode: the subscription ends locally now, while canceling the provider schedule stays held in Provider Outbox until provider writes are enabled."
              : "Destructive provider actions are disarmed: the subscription ends locally now, while canceling the provider schedule stays held in Provider Outbox until armed."}
          </p>
        )}
      </TypedConfirmDialog>
    </>
  )
}

export function dunningSkippedSummary(summary: DunningSummaryData): {
  count: number
  mrr: CurrencyAmount[]
} {
  const count = Math.max(
    0,
    summary.recoverable.count -
      summary.auto_retrying.count -
      summary.waiting_on_new_card.count
  )
  if (count === 0) return { count: 0, mrr: [] }
  const subtract = new Map<string, string>()
  for (const bucket of [
    summary.auto_retrying.mrr,
    summary.waiting_on_new_card.mrr,
  ]) {
    for (const entry of bucket ?? []) {
      const prev = subtract.get(entry.currency)
      subtract.set(
        entry.currency,
        prev ? (addDecimals(prev, entry.amount) ?? prev) : entry.amount
      )
    }
  }
  const mrr: CurrencyAmount[] = []
  for (const entry of summary.recoverable.mrr ?? []) {
    const sub = subtract.get(entry.currency)
    const diff = sub ? subDecimals(entry.amount, sub) : entry.amount
    if (diff && isPositiveDecimal(diff)) {
      mrr.push({ currency: entry.currency, amount: diff })
    }
  }
  return { count, mrr }
}

function DunningSummaryStrip({ summary }: { summary: DunningSummaryData }) {
  const skipped = dunningSkippedSummary(summary)
  return (
    <div className="flex flex-col gap-3" data-testid="dunning-summary-strip">
      <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
        <Card data-testid="dunning-recoverable-card">
          <CardHeader className="pb-1">
            <CardTitle className="text-xs font-normal text-muted-foreground uppercase">
              In dunning (recoverable)
            </CardTitle>
          </CardHeader>
          <CardContent className="flex flex-col gap-0.5 tabular-nums">
            <span className="text-xl font-semibold">
              {summary.recoverable.count.toLocaleString()}
            </span>
            <span className="text-sm font-medium text-muted-foreground">
              {formatMRRTotals(summary.recoverable.mrr)}
            </span>
            {skipped.count > 0 && (
              <span
                className="text-xs text-muted-foreground"
                data-testid="dunning-skipped-caption"
              >
                Includes {skipped.count.toLocaleString()} skipped near next
                billing
                {skipped.mrr.length > 0
                  ? ` (${formatMRRTotals(skipped.mrr)})`
                  : ""}
              </span>
            )}
          </CardContent>
        </Card>

        <Card data-testid="dunning-auto-retrying-card">
          <CardHeader className="pb-1">
            <CardTitle className="text-xs font-normal text-muted-foreground uppercase">
              Auto-retrying
            </CardTitle>
          </CardHeader>
          <CardContent className="flex flex-col gap-0.5 tabular-nums">
            <span className="text-xl font-semibold">
              {summary.auto_retrying.count.toLocaleString()}
            </span>
            <span className="text-sm font-medium text-muted-foreground">
              {formatMRRTotals(summary.auto_retrying.mrr)}
            </span>
            {summary.resumed_backlog.count > 0 && (
              <span className="text-xs text-muted-foreground">
                Includes {summary.resumed_backlog.count.toLocaleString()}{" "}
                resumed backlog ({formatMRRTotals(summary.resumed_backlog.mrr)})
              </span>
            )}
          </CardContent>
        </Card>

        <Card data-testid="dunning-waiting-card">
          <CardHeader className="pb-1">
            <CardTitle className="text-xs font-normal text-muted-foreground uppercase">
              Waiting on new card
            </CardTitle>
          </CardHeader>
          <CardContent className="flex flex-col gap-0.5 tabular-nums">
            <span className="text-xl font-semibold">
              {summary.waiting_on_new_card.count.toLocaleString()}
            </span>
            <span className="text-sm font-medium text-muted-foreground">
              {formatMRRTotals(summary.waiting_on_new_card.mrr)}
            </span>
            <span className="text-xs text-muted-foreground">
              Expired, lost, or invalid card
            </span>
          </CardContent>
        </Card>

        <Card
          className="border-dashed bg-muted/30"
          data-testid="dunning-non-recoverable-card"
        >
          <CardHeader className="pb-1">
            <CardTitle className="text-xs font-normal text-muted-foreground uppercase">
              Non-recoverable churn (30d)
            </CardTitle>
          </CardHeader>
          <CardContent className="flex flex-col gap-0.5 tabular-nums">
            <span className="text-xl font-semibold">
              {summary.non_recoverable_30d.count.toLocaleString()}
            </span>
            <span className="text-sm font-medium text-muted-foreground">
              {formatMRRTotals(summary.non_recoverable_30d.mrr)}
            </span>
            <span className="text-xs text-muted-foreground">
              Stolen, fraud, or stop recurring · excluded from recoverable
            </span>
          </CardContent>
        </Card>
      </div>

      {summary.aging.length > 0 && (
        <Card data-testid="dunning-aging-card">
          <CardHeader className="pb-2">
            <CardTitle className="text-xs font-normal text-muted-foreground uppercase">
              Recoverable dunning aging
            </CardTitle>
          </CardHeader>
          <CardContent>
            <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
              {summary.aging.map((bucket) => (
                <div
                  key={bucket.bucket}
                  className="flex flex-col gap-0.5 rounded-md border px-3 py-2 tabular-nums"
                  data-aging-bucket={bucket.bucket}
                >
                  <span className="text-xs font-medium text-muted-foreground">
                    {dunningAgeBucketLabel(bucket.bucket)}
                  </span>
                  <span className="text-base font-semibold">
                    {bucket.count.toLocaleString()}
                  </span>
                  <span className="text-xs text-muted-foreground">
                    {formatMRRTotals(bucket.mrr)}
                  </span>
                </div>
              ))}
            </div>
          </CardContent>
        </Card>
      )}
    </div>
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

  const [activeTab, setActiveTab] = React.useState<"dunning" | "schedule">(
    "dunning"
  )
  const [planPage, setPlanPage] = React.useState(0)
  const [planPageSize, setPlanPageSize] = React.useState(25)
  const planCases = plan.data?.cases ?? []
  const planPageCount = Math.max(1, Math.ceil(planCases.length / planPageSize))
  const safePlanPage = Math.min(planPage, planPageCount - 1)
  const planStart = safePlanPage * planPageSize
  const visiblePlanCases = planCases.slice(planStart, planStart + planPageSize)
  const effectiveTab =
    activeTab === "schedule" && planCases.length > 0 ? "schedule" : "dunning"

  const columns: ColumnDef<AdminSubscription, unknown>[] = [
    {
      header: "Customer",
      meta: { cellClassName: "max-w-44" },
      cell: ({ row }) => (
        <CustomerName contact={row.original.customer_contact} />
      ),
    },
    {
      header: "Attempts",
      meta: { cellClassName: "whitespace-normal" },
      cell: ({ row }) => {
        const d = row.original.dunning
        if (!d) return "—"
        const label = dunningAttempt(d)
        if (d.paused && !d.waiting_for_new_card) {
          return (
            <span className="tabular-nums">
              {label}
              <span className="text-muted-foreground"> · paused</span>
            </span>
          )
        }
        return <span className="tabular-nums">{label}</span>
      },
    },
    {
      header: "Next attempt",
      meta: { cellClassName: "max-w-48 whitespace-normal" },
      cell: ({ row }) => {
        const d = row.original.dunning
        const scheduledAt = d?.waiting_for_new_card
          ? d.final_retry_at
          : d?.next_retry_at
        if (d?.paused && !d.waiting_for_new_card) {
          return (
            <span className="text-muted-foreground tabular-nums">
              {scheduledAt ? `Paused (${formatDate(scheduledAt)})` : "Paused"}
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
      meta: { cellClassName: "max-w-44 whitespace-normal" },
      cell: ({ row }) =>
        row.original.dunning?.last_failure_reason
          ? statusLabel(row.original.dunning.last_failure_reason)
          : "—",
    },
    {
      header: "Amount",
      meta: { cellClassName: "tabular-nums" },
      cell: ({ row }) =>
        row.original.dunning ? dunningAmountDue(row.original.dunning) : "—",
    },
    {
      header: "",
      id: "stop",
      meta: { headerClassName: "w-px", cellClassName: "w-px text-right" },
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
      {plan.error && !plan.data && (
        <div
          role="alert"
          data-testid="dunning-plan-error"
          className="flex flex-wrap items-center gap-3 rounded-md border border-destructive/40 px-3 py-2 text-sm"
        >
          <span>Couldn't load the collection schedule.</span>
          <Button
            type="button"
            size="sm"
            variant="outline"
            disabled={plan.isFetching}
            onClick={() => void plan.refetch()}
          >
            Try again
          </Button>
        </div>
      )}
      {plan.data?.summary && <DunningSummaryStrip summary={plan.data.summary} />}
      {planCases.length > 0 ? (
        <Tabs
          value={effectiveTab}
          onValueChange={(value) =>
            setActiveTab(value === "schedule" ? "schedule" : "dunning")
          }
        >
          <TabsList
            variant="line"
            className="w-full justify-start gap-6 overflow-x-auto rounded-none p-0"
          >
            <TabsTrigger
              value="dunning"
              className="h-8 flex-none px-0 after:inset-x-0 after:bottom-0 after:h-0.5 after:bg-primary pointer-coarse:h-10"
            >
              In dunning
            </TabsTrigger>
            <TabsTrigger
              value="schedule"
              className="h-8 flex-none px-0 after:inset-x-0 after:bottom-0 after:h-0.5 after:bg-primary pointer-coarse:h-10"
            >
              Collection schedule ({planCases.length.toLocaleString()})
            </TabsTrigger>
          </TabsList>
        </Tabs>
      ) : (
        <h2 className="text-lg font-medium">In dunning</h2>
      )}
      {effectiveTab === "dunning" ? (
        <>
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
        </>
      ) : (
        <>
          <p className="text-sm text-muted-foreground">
            {plan.data?.attempts_per_day} attempts a day: the auto-retrying
            resumed backlog in the order its first attempts will run. A read
            decides each overdue renewal first; one last paid more than six
            months ago ends unpaid without a charge.
            {plan.data?.summary &&
              plan.data.summary.waiting_on_new_card.count > 0 && (
                <>
                  {" "}
                  {plan.data.summary.waiting_on_new_card.count.toLocaleString()}{" "}
                  waiting on a new card{" "}
                  {plan.data.summary.waiting_on_new_card.count === 1
                    ? "is"
                    : "are"}{" "}
                  excluded from automatic retry until the customer updates their
                  card.
                </>
              )}
          </p>
          {plan.data?.truncated && (
            <p
              role="note"
              data-testid="dunning-plan-truncated-notice"
              className="rounded-md border bg-muted/40 px-3 py-2 text-xs text-muted-foreground"
            >
              Showing the first {planCases.length.toLocaleString()} queued cases;
              more resumed or overdue schedules wait beyond this preview.
            </p>
          )}
          <DataTable
            columns={planColumns}
            data={visiblePlanCases}
            loading={plan.isPending}
            onRowClick={(row) =>
              navigate(`/subscriptions/${row.subscription_id}`)
            }
          />
          {planCases.length > PLAN_PAGE_SIZES[0] && (
            <div
              className="flex flex-wrap items-center justify-between gap-x-6 gap-y-2 text-sm text-muted-foreground"
              data-testid="dunning-plan-pager"
            >
              <p className="tabular-nums" aria-live="polite">
                Showing {(planStart + 1).toLocaleString()}–
                {(planStart + visiblePlanCases.length).toLocaleString()} of{" "}
                {planCases.length.toLocaleString()}
              </p>
              <div className="flex flex-wrap items-center gap-x-4 gap-y-2">
                <div className="flex items-center gap-2">
                  <span>Rows per page</span>
                  <Select
                    items={PLAN_PAGE_SIZES.map((n) => ({
                      value: String(n),
                      label: String(n),
                    }))}
                    value={String(planPageSize)}
                    onValueChange={(value) => {
                      if (!value) return
                      setPlanPageSize(Number(value))
                      setPlanPage(0)
                    }}
                  >
                    <SelectTrigger size="sm" aria-label="Plan rows per page">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      {PLAN_PAGE_SIZES.map((n) => (
                        <SelectItem key={n} value={String(n)}>
                          {n}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                </div>
                <div className="flex gap-1">
                  <Button
                    variant="ghost"
                    size="icon"
                    aria-label="First plan page"
                    disabled={safePlanPage === 0}
                    onClick={() => setPlanPage(0)}
                  >
                    <HugeiconsIcon
                      icon={ArrowLeftDoubleIcon}
                      className="size-4"
                    />
                  </Button>
                  <Button
                    variant="ghost"
                    size="icon"
                    aria-label="Previous plan page"
                    disabled={safePlanPage === 0}
                    onClick={() => setPlanPage((p) => Math.max(0, p - 1))}
                  >
                    <HugeiconsIcon icon={ArrowLeft01Icon} className="size-4" />
                  </Button>
                  <Button
                    variant="ghost"
                    size="icon"
                    aria-label="Next plan page"
                    disabled={safePlanPage + 1 >= planPageCount}
                    onClick={() =>
                      setPlanPage((p) => Math.min(planPageCount - 1, p + 1))
                    }
                  >
                    <HugeiconsIcon icon={ArrowRight01Icon} className="size-4" />
                  </Button>
                </div>
              </div>
            </div>
          )}
        </>
      )}
    </div>
  )
}
