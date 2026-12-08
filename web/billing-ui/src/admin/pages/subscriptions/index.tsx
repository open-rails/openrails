import { AdminMessage, useAdminUI } from "#orba/ui-context"
import { useAdminServices } from "#orba/context"
import { HugeiconsIcon } from "@hugeicons/react"
import { Cancel01Icon, Download01Icon } from "@hugeicons/core-free-icons"
import { useNavigate, useSearchParams } from "#orba/router"
import { useMutation, useQuery } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import type { Customer } from "#orck/wire"

import { CursorPager } from "#orba/components/cursor-pager"
import { CustomerName } from "#orba/components/customer-name"
import { CustomerSearch } from "#orba/components/customer-search"
import { DataTable } from "#orba/components/data-table"
import { Button } from "#orba/components/ui/button"
import { Input } from "#orba/components/ui/input"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "#orba/components/ui/select"
import { Tabs, TabsList, TabsTrigger } from "#orba/components/ui/tabs"
import type { SubscriptionFilters } from "#orba/lib/api/endpoints"
import type { AdminSubscription } from "#orba/lib/api/types"
import { useCatalogArea, useMerchantConfig } from "#orba/lib/capabilities"
import { downloadCsv } from "#orba/lib/csv"
import { useUrlCursor } from "#orba/lib/cursor-pages"
import {
  customerLabel,
  cycleLabel,
  formatDay,
  formatMonthly,
  railLabel,
} from "#orba/lib/format"

import {
  STATUS_TABS,
  SYNC_FILTERS,
  SubscriptionStatus,
  endReason,
  statusLabel,
  subStatusLabel,
} from "./status"
import { isView, subscriptionViews, viewFilters } from "./views"

const RAILS = ["nmi", "ccbill", "stripe", "solana"]

// The date filters are days where the list shows its dates: the viewer's own
// time zone, as formatDay reads them. The API takes instants, so a day is
// sent as its first instant, or as its last one PostgreSQL's microseconds
// hold for the inclusive end. A day the URL mangled is sent as it is, for the
// API to refuse.
const dayStart = (day: string) => new Date(`${day}T00:00`)

function dayFrom(day: string): string {
  const start = dayStart(day)
  return Number.isNaN(start.getTime()) ? day : start.toISOString()
}

function dayThrough(day: string): string {
  const next = dayStart(day)
  if (Number.isNaN(next.getTime())) return day
  next.setDate(next.getDate() + 1)
  const last = new Date(next.getTime() - 1000).toISOString().slice(0, 19)
  return `${last}.999999Z`
}

// periodEnd is when a subscription's paid access ends or ended.
function periodEnd(sub: AdminSubscription): string | null {
  return sub.status === "ended" ? sub.ended_at : sub.current_period_ends_at
}

export function SubscriptionsPage() {
  const { toastApiError, adminMutations, adminQueries } = useAdminServices()

  const { text: adminText } = useAdminUI()

  const [params, setParams] = useSearchParams()
  const view = params.get("view") ?? ""
  const statusParam = params.get("status") ?? ""
  const subStatusParam = params.get("sub_status") ?? ""
  const syncStatusParam = params.get("sync_status") ?? ""
  const cancelAtPeriodEndParam = params.get("cancel_at_period_end") ?? ""
  const activeTab = statusParam
  const rail = params.get("rail") ?? ""
  const product = params.get("product_id") ?? ""
  const startedAfter = params.get("started_after") ?? ""
  const startedBefore = params.get("started_before") ?? ""
  const userId = params.get("customer_id") ?? ""
  const customerChip = params.get("customer") ?? ""
  const navigate = useNavigate()
  const exportSubscriptions = useMutation(adminMutations.exportSubscriptions())
  const catalog = useCatalogArea()
  const config = useMerchantConfig()
  const { data: products } = useQuery({
    ...adminQueries.allProducts(),
    enabled: catalog,
  })
  const { data: psps } = useQuery({ ...adminQueries.psps(), enabled: config })
  const pspKey = new Map((psps?.data ?? []).map((p) => [p.id, p.key]))

  // A view sets its own status and order; otherwise the latest start first.
  const viewed = isView(view) ? viewFilters(view) : null
  const filters: SubscriptionFilters = {
    ...(viewed ?? {
      sort: "started_at",
      ...(statusParam ? { status: statusParam } : {}),
      ...(subStatusParam ? { sub_status: subStatusParam } : {}),
      ...(cancelAtPeriodEndParam
        ? { cancel_at_period_end: cancelAtPeriodEndParam }
        : {}),
    }),
    ...(syncStatusParam ? { sync_status: syncStatusParam } : {}),
    ...(rail ? { rail } : {}),
    ...(product ? { product_id: product } : {}),
    ...(startedAfter ? { started_after: dayFrom(startedAfter) } : {}),
    ...(startedBefore ? { started_before: dayThrough(startedBefore) } : {}),
    ...(userId ? { customer_id: userId } : {}),
  }
  const pages = useUrlCursor()
  const {
    data,
    isPending: loading,
    isFetching,
    error,
    refetch,
  } = useQuery(adminQueries.subscriptions(filters, pages.size, pages.cursor))

  // A filter change starts at the first page.
  const setFilters = (values: Record<string, string>) => {
    const p = new URLSearchParams(params)
    for (const [key, value] of Object.entries(values)) {
      if (value) p.set(key, value)
      else p.delete(key)
    }
    p.delete("cursor")
    setParams(p)
  }

  // The subscriptions API has no free-text search: CustomerSearch resolves
  // the term to a customer, then the list filters by its id.
  const pickCustomer = (c: Customer) =>
    setFilters({ customer_id: c.id, customer: customerLabel(c.contact) })

  const columns: ColumnDef<AdminSubscription, unknown>[] = [
    {
      header: "Customer",
      cell: ({ row }) => (
        <CustomerName contact={row.original.customer_contact} />
      ),
    },
    {
      header: "Product",
      cell: ({ row }) =>
        row.original.product?.display_name ?? (
          <span className="text-muted-foreground">
            {adminText("Unknown product")}
          </span>
        ),
    },
    {
      header: "Amount",
      cell: ({ row }) =>
        row.original.terms ? (
          <span className="tabular-nums" data-amount="">
            {formatMonthly(row.original.terms)}
          </span>
        ) : (
          <span className="text-muted-foreground" data-amount="">
            {adminText("Amount pending provider read")}
          </span>
        ),
    },
    {
      header: "Status",
      cell: ({ row }) => <SubscriptionStatus sub={row.original} dunning />,
    },
    {
      header: "Started",
      cell: ({ row }) => (
        <span className="text-muted-foreground tabular-nums">
          {row.original.started_at
            ? formatDay(row.original.started_at)
            : adminText("Unknown")}
        </span>
      ),
    },
    {
      header: "Period ends",
      cell: ({ row }) => (
        <span className="text-muted-foreground tabular-nums">
          {periodEnd(row.original)
            ? formatDay(periodEnd(row.original))
            : adminText("Unknown")}
        </span>
      ),
    },
    {
      header: "Billed by",
      cell: ({ row }) => {
        const key = pspKey.get(row.original.psp_id)
        return (
          <span className="text-muted-foreground">
            {railLabel(row.original.rail)}
            {key ? ` · ${key}` : ""}
          </span>
        )
      },
    },
  ]

  const exportCsv = async () => {
    try {
      const rows = await exportSubscriptions.mutateAsync(filters)
      downloadCsv(
        `subscriptions-${view || activeTab || "all"}-${new Date().toISOString().slice(0, 10)}.csv`,
        [
          "id",
          "customer_id",
          "username",
          "email",
          "product",
          "status",
          "sub_status",
          "sync_status",
          "end_reason",
          "amount",
          "currency",
          "cycle",
          "monthly_amount",
          "amount_source",
          "started_at",
          "period_ends_at",
          "ended_at",
          "canceled_at",
          "rail",
          "psp",
        ],
        rows.map((r) => [
          r.id,
          r.customer_id,
          r.customer_contact?.username,
          r.customer_contact?.email,
          r.product?.display_name,
          statusLabel(r),
          r.sub_status ?? "",
          r.sync_status,
          r.status === "ended"
            ? (subStatusLabel(r.sub_status) ?? endReason(r.cancel_type))
            : "",
          r.terms?.amount,
          r.terms?.currency,
          r.terms
            ? cycleLabel(r.terms.interval_months, r.terms.interval_hours)
            : "",
          r.terms?.monthly_amount,
          r.terms?.source,
          r.started_at,
          r.current_period_ends_at,
          r.ended_at,
          r.canceled_at,
          r.rail,
          pspKey.get(r.psp_id) ?? r.psp_id,
        ])
      )
    } catch (err) {
      toastApiError(err, "Export subscriptions")
    }
  }

  const productItems = [
    { value: "all", label: adminText("All products") },
    ...(products?.data ?? []).map((p) => ({
      value: p.id,
      label: p.display_name,
    })),
  ]
  const syncItems = SYNC_FILTERS.map((s) => ({
    value: s.value,
    label: adminText(s.label),
  }))
  const viewItems = [
    { value: "none", label: adminText("No saved view") },
    ...Object.entries(subscriptionViews).map(([value, v]) => ({
      value,
      label: adminText(v.label),
    })),
  ]

  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h1 className="text-2xl font-semibold tracking-tight">
          <AdminMessage id={"Subscriptions"} />
        </h1>
        <div className="flex w-full flex-wrap items-center gap-3 sm:w-auto">
          <CustomerSearch onPick={pickCustomer} />
          <Button
            variant="outline"
            size="sm"
            onClick={exportCsv}
            disabled={
              exportSubscriptions.isPending ||
              loading ||
              (data?.data.length ?? 0) === 0
            }
          >
            <HugeiconsIcon icon={Download01Icon} className="size-4" />
            {exportSubscriptions.isPending ? "Exporting…" : "Export CSV"}
          </Button>
        </div>
      </div>

      <Tabs
        value={isView(view) ? "" : activeTab}
        onValueChange={(v) => {
          const tab = STATUS_TABS.find((t) => t.value === v)
          setFilters({
            status: tab?.status ?? "",
            sub_status: "",
            cancel_at_period_end: "",
            view: "",
          })
        }}
      >
        <TabsList
          variant="line"
          className="w-full justify-start gap-6 overflow-x-auto rounded-none p-0"
        >
          {[{ value: "", label: "All" }, ...STATUS_TABS].map((t) => (
            <TabsTrigger
              key={t.value}
              value={t.value}
              className="h-8 flex-none px-0 after:inset-x-0 after:bottom-0 after:h-0.5 after:bg-primary pointer-coarse:h-10"
            >
              {adminText(t.label)}
            </TabsTrigger>
          ))}
        </TabsList>
      </Tabs>

      <div className="flex flex-wrap items-end gap-3">
        <Select
          items={productItems}
          value={product || "all"}
          onValueChange={(v) =>
            setFilters({ product_id: !v || v === "all" ? "" : v })
          }
        >
          <SelectTrigger className="w-48" aria-label={adminText("Product")}>
            <SelectValue placeholder={adminText("Product")} />
          </SelectTrigger>
          <SelectContent>
            {productItems.map((p) => (
              <SelectItem key={p.value} value={p.value}>
                {p.label}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        <Select
          items={[
            { value: "all", label: adminText("All providers") },
            ...RAILS.map((r) => ({ value: r, label: railLabel(r) })),
          ]}
          value={rail || "all"}
          onValueChange={(v) =>
            setFilters({ rail: !v || v === "all" ? "" : v })
          }
        >
          <SelectTrigger className="w-40" aria-label={adminText("Provider")}>
            <SelectValue placeholder={adminText("Provider")} />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">
              <AdminMessage id={"All providers"} />
            </SelectItem>
            {RAILS.map((r) => (
              <SelectItem key={r} value={r}>
                {railLabel(r)}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        <label className="grid gap-1 text-xs text-muted-foreground">
          <AdminMessage id={"Started from"} />
          <Input
            type="date"
            className="w-40"
            value={startedAfter}
            onChange={(e) => setFilters({ started_after: e.target.value })}
          />
        </label>
        <label className="grid gap-1 text-xs text-muted-foreground">
          <AdminMessage id={"Started to"} />
          <Input
            type="date"
            className="w-40"
            value={startedBefore}
            onChange={(e) => setFilters({ started_before: e.target.value })}
          />
        </label>
        <div className="grid gap-1 text-xs text-muted-foreground">
          <span>
            <AdminMessage id={"Sync"} />
          </span>
          <Select
            items={syncItems}
            value={syncStatusParam || "all"}
            onValueChange={(v) =>
              setFilters({ sync_status: !v || v === "all" ? "" : v })
            }
          >
            <SelectTrigger className="w-36" aria-label={adminText("Sync")}>
              <SelectValue placeholder={adminText("All")} />
            </SelectTrigger>
            <SelectContent>
              {syncItems.map((s) => (
                <SelectItem key={s.value} value={s.value}>
                  {s.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
        <Select
          items={viewItems}
          value={isView(view) ? view : "none"}
          onValueChange={(v) =>
            setFilters({
              view: !v || v === "none" ? "" : v,
              status: "",
              sub_status: "",
              cancel_at_period_end: "",
            })
          }
        >
          <SelectTrigger className="w-44" aria-label={adminText("Saved view")}>
            <SelectValue placeholder={adminText("Saved view")} />
          </SelectTrigger>
          <SelectContent>
            {viewItems.map((v) => (
              <SelectItem key={v.value} value={v.value}>
                {v.label}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      </div>

      {userId ? (
        <div className="flex items-center gap-2 text-sm">
          <span className="text-muted-foreground">
            <AdminMessage id={"Customer"} />
          </span>
          <span className="inline-flex items-center gap-1 rounded-md bg-muted py-0.5 pr-1 pl-2 font-medium">
            {customerChip || adminText("No contact")}
            <Button
              variant="ghost"
              size="icon"
              className="size-5"
              aria-label={adminText("Clear customer filter")}
              onClick={() => setFilters({ customer_id: "", customer: "" })}
            >
              <HugeiconsIcon icon={Cancel01Icon} className="size-3" />
            </Button>
          </span>
        </div>
      ) : null}

      <DataTable
        columns={columns}
        data={data?.data ?? []}
        loading={loading}
        onRowClick={(row) => navigate(`/subscriptions/${row.id}`)}
        emptyMessage="No subscriptions match."
        error={error}
        onRetry={() => void refetch()}
      />
      <CursorPager
        pages={pages}
        rows={data?.data?.length ?? 0}
        nextCursor={data?.next_cursor}
        busy={isFetching}
      />
    </div>
  )
}
