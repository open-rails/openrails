import * as React from "react"
import { HugeiconsIcon } from "@hugeicons/react"
import { Download01Icon } from "@hugeicons/core-free-icons"
import { keepPreviousData, useQuery } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import type {
  DunningBucket,
  ExpiringCard,
  ExpiringCardsSummary,
} from "#orck/wire"

import { CursorPager } from "#orba/components/cursor-pager"
import { CustomerName } from "#orba/components/customer-name"
import { DataTable } from "#orba/components/data-table"
import { StatusBadge } from "#orba/components/status-badge"
import { Badge } from "#orba/components/ui/badge"
import { Button } from "#orba/components/ui/button"
import {
  Card,
  CardContent,
  CardHeader,
  CardTitle,
} from "#orba/components/ui/card"
import { Tabs, TabsList, TabsTrigger } from "#orba/components/ui/tabs"
import { useAdminServices } from "#orba/context"
import type { ExpiringCardWindowFilter } from "#orba/lib/api/endpoints"
import { downloadCsv } from "#orba/lib/csv"
import { useUrlCursor } from "#orba/lib/cursor-pages"
import {
  formatCard,
  formatCardExpiry,
  formatDay,
  formatMoneyCode,
} from "#orba/lib/format"
import { formatMRRTotals } from "#orba/pages/subscriptions/dunning"
import { Link, useNavigate, useSearchParams } from "#orba/router"

const WINDOW_TABS: {
  value: "" | ExpiringCardWindowFilter
  label: string
}[] = [
  { value: "", label: "All" },
  { value: "expired", label: "Expired" },
  { value: "this_month", label: "This month" },
  { value: "expiring_soon", label: "Expiring soon" },
]

function isWindowFilter(v: string): v is ExpiringCardWindowFilter {
  return (
    v === "expired" ||
    v === "this_month" ||
    v === "next_60_days" ||
    v === "expiring_soon"
  )
}

function windowBadge(window: ExpiringCard["window"]) {
  switch (window) {
    case "expired":
      return <Badge variant="destructive">Expired</Badge>
    case "this_month":
      return (
        <Badge variant="secondary" className="bg-held-surface text-held">
          This month
        </Badge>
      )
    case "next_60_days":
      return <Badge variant="secondary">Next 60 days</Badge>
  }
}

type ExpiringCardsSummaryView = ExpiringCardsSummary & {
  past_due?: DunningBucket
}

function ExpiringSummaryStrip({
  summary,
}: {
  summary: ExpiringCardsSummaryView
}) {
  return (
    <div
      className="grid gap-3 sm:grid-cols-3"
      data-testid="expiring-cards-summary"
    >
      <Card data-testid="expiring-cards-expired-card">
        <CardHeader className="pb-1">
          <CardTitle className="text-xs font-normal text-muted-foreground uppercase">
            Expired
          </CardTitle>
        </CardHeader>
        <CardContent className="flex flex-col gap-0.5 tabular-nums">
          <span className="text-xl font-semibold">
            {summary.expired.count.toLocaleString()}
          </span>
          <span className="text-sm font-medium text-muted-foreground">
            {formatMRRTotals(summary.expired.mrr)}
          </span>
        </CardContent>
      </Card>

      <Card data-testid="expiring-cards-soon-card">
        <CardHeader className="pb-1">
          <CardTitle className="text-xs font-normal text-muted-foreground uppercase">
            Expiring soon (60d)
          </CardTitle>
        </CardHeader>
        <CardContent className="flex flex-col gap-0.5 tabular-nums">
          <span className="text-xl font-semibold">
            {summary.expiring_soon.count.toLocaleString()}
          </span>
          <span className="text-sm font-medium text-muted-foreground">
            {formatMRRTotals(summary.expiring_soon.mrr)}
          </span>
          {summary.expiring_soon.count > 0 && (
            <span className="text-xs text-muted-foreground">
              {summary.this_month.count.toLocaleString()} this month ·{" "}
              {summary.next_60_days.count.toLocaleString()} next 60 days
            </span>
          )}
        </CardContent>
      </Card>

      <Card data-testid="expiring-cards-total-card">
        <CardHeader className="pb-1">
          <CardTitle className="text-xs font-normal text-muted-foreground uppercase">
            Total MRR at risk
          </CardTitle>
        </CardHeader>
        <CardContent className="flex flex-col gap-0.5 tabular-nums">
          <span className="text-xl font-semibold">
            {summary.total.count.toLocaleString()}
          </span>
          <span className="text-sm font-medium text-muted-foreground">
            {formatMRRTotals(summary.total.mrr)}
          </span>
          {summary.past_due && summary.past_due.count > 0 && (
            <span
              className="text-xs text-muted-foreground"
              data-testid="expiring-cards-past-due-note"
            >
              Includes {summary.past_due.count.toLocaleString()} past due (
              {formatMRRTotals(summary.past_due.mrr)}) already in{" "}
              <Link
                to="/subscriptions/dunning"
                className="underline underline-offset-2 hover:text-foreground"
              >
                Dunning
              </Link>
            </span>
          )}
        </CardContent>
      </Card>
    </div>
  )
}

// ExpiringCardsPage lists active and past-due non-canceling subscriptions whose
// saved card has already expired or expires within 60 days, with CSV export.
export function ExpiringCardsPage() {
  const { listExpiringCards, queryRoot, toastApiError } = useAdminServices()
  const [params, setParams] = useSearchParams()
  const navigate = useNavigate()
  const rawWindow = params.get("window") ?? ""
  const windowFilter: ExpiringCardWindowFilter | undefined = isWindowFilter(
    rawWindow
  )
    ? rawWindow
    : undefined
  const activeTab =
    windowFilter === "next_60_days" ? "expiring_soon" : (windowFilter ?? "")

  const pages = useUrlCursor(25)
  const [exporting, setExporting] = React.useState(false)

  const query = useQuery({
    queryKey: [
      ...queryRoot(),
      "customers",
      "expiring-cards",
      {
        window: windowFilter ?? "",
        limit: pages.size,
        cursor: pages.cursor,
      },
    ],
    queryFn: ({ signal }) =>
      listExpiringCards(
        { window: windowFilter },
        pages.size,
        pages.cursor || undefined,
        signal
      ),
    placeholderData: keepPreviousData,
    meta: { errorAction: "Load expiring cards" },
  })

  const rows = query.data?.data ?? []

  const setWindow = (next: string) => {
    const p = new URLSearchParams(params)
    if (next) p.set("window", next)
    else p.delete("window")
    p.delete("cursor")
    setParams(p)
  }

  const exportCsv = async () => {
    setExporting(true)
    try {
      const all: ExpiringCard[] = []
      let cursor: string | undefined
      for (;;) {
        const page = await listExpiringCards(
          { window: windowFilter },
          200,
          cursor
        )
        all.push(...page.data)
        if (!page.next_cursor || page.data.length === 0) break
        cursor = page.next_cursor
      }
      downloadCsv(
        `expiring-cards-${windowFilter ?? "all"}-${new Date().toISOString().slice(0, 10)}.csv`,
        [
          "subscription_id",
          "customer_id",
          "username",
          "email",
          "status",
          "product_id",
          "product",
          "monthly_amount",
          "currency",
          "card_brand",
          "card_last4",
          "exp_month",
          "exp_year",
          "window",
          "next_billing_at",
        ],
        all.map((r) => [
          r.subscription_id,
          r.customer_id,
          r.customer_contact?.username ?? "",
          r.customer_contact?.email ?? "",
          r.status,
          r.product_id,
          r.product_name,
          r.monthly_amount ?? "",
          r.currency ?? "",
          r.card.brand ?? "",
          r.card.last4 ?? "",
          r.card.exp_month ?? "",
          r.card.exp_year ?? "",
          r.window,
          r.next_billing_at ?? "",
        ])
      )
    } catch (err) {
      toastApiError(err, "Export expiring cards")
    } finally {
      setExporting(false)
    }
  }

  const columns: ColumnDef<ExpiringCard, unknown>[] = [
    {
      header: "Customer",
      cell: ({ row }) => (
        <Link
          className="underline-offset-2 hover:underline"
          to={`/customers/${row.original.customer_id}`}
          onClick={(e) => e.stopPropagation()}
        >
          <CustomerName contact={row.original.customer_contact} detail />
        </Link>
      ),
    },
    {
      header: "Product",
      cell: ({ row }) => row.original.product_name,
    },
    {
      header: "Status",
      cell: ({ row }) => <StatusBadge status={row.original.status} />,
    },
    {
      header: "Monthly",
      cell: ({ row }) =>
        row.original.monthly_amount && row.original.currency ? (
          <span className="tabular-nums">
            {formatMoneyCode(
              row.original.monthly_amount,
              row.original.currency
            )}{" "}
            / mo
          </span>
        ) : (
          <span className="text-muted-foreground">—</span>
        ),
    },
    {
      header: "Card",
      cell: ({ row }) => (
        <span className="flex flex-col tabular-nums">
          <span>{formatCard(row.original.card)}</span>
          <span className="text-xs text-muted-foreground">
            Expires {formatCardExpiry(row.original.card)}
          </span>
        </span>
      ),
    },
    {
      header: "Window",
      cell: ({ row }) => windowBadge(row.original.window),
    },
    {
      header: "Next billing",
      cell: ({ row }) => (
        <span className="text-muted-foreground tabular-nums">
          {row.original.next_billing_at
            ? formatDay(row.original.next_billing_at)
            : "—"}
        </span>
      ),
    },
  ]

  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="grid gap-1">
          <h1 className="text-2xl font-semibold tracking-tight">
            Expiring cards
          </h1>
          <p className="text-sm text-muted-foreground">
            Active and past-due subscriptions whose saved card has already
            expired without a newer successful charge or expires within 60 days.
          </p>
        </div>
        <Button
          variant="outline"
          size="sm"
          onClick={() => void exportCsv()}
          disabled={exporting || query.isPending || rows.length === 0}
        >
          <HugeiconsIcon icon={Download01Icon} className="size-4" />
          {exporting ? "Exporting…" : "Export CSV"}
        </Button>
      </div>

      {query.data?.summary && (
        <ExpiringSummaryStrip summary={query.data.summary} />
      )}

      <Tabs value={activeTab} onValueChange={setWindow}>
        <TabsList
          variant="line"
          className="w-full justify-start gap-6 overflow-x-auto rounded-none p-0"
        >
          {WINDOW_TABS.map((t) => (
            <TabsTrigger
              key={t.value}
              value={t.value}
              className="h-8 flex-none px-0 after:inset-x-0 after:bottom-0 after:h-0.5 after:bg-primary pointer-coarse:h-10"
            >
              {t.label}
            </TabsTrigger>
          ))}
        </TabsList>
      </Tabs>

      <DataTable
        columns={columns}
        data={rows}
        loading={query.isPending}
        onRowClick={(row) => navigate(`/subscriptions/${row.subscription_id}`)}
        emptyMessage="No active or past-due subscriptions have an expired or expiring card."
        error={query.error}
        onRetry={() => void query.refetch()}
      />
      {!query.error && (
        <CursorPager
          pages={pages}
          rows={rows.length}
          nextCursor={query.data?.next_cursor}
          busy={query.isFetching}
        />
      )}
    </div>
  )
}
