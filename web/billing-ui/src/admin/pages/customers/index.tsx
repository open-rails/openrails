import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { useAdminServices } from "#orck/admin/context"
import { HugeiconsIcon } from "@hugeicons/react"
import { Download01Icon, Search01Icon } from "@hugeicons/core-free-icons"
import * as React from "react"
import { useNavigate, useSearchParams } from "#orck/admin/router"
import { useMutation, useQuery } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"

import { CursorPager } from "#orck/admin/components/cursor-pager"
import { useUrlCursor } from "#orck/admin/lib/cursor-pages"
import { DataTable } from "#orck/admin/components/data-table"
import { Button } from "#orck/admin/components/ui/button"
import { Input } from "#orck/admin/components/ui/input"
import { Tabs, TabsList, TabsTrigger } from "#orck/admin/components/ui/tabs"
import type { CustomerFilter } from "#orck/admin/lib/api/endpoints"
import type { Customer } from "#orck/client/generated/wire"
import { downloadCsv } from "#orck/admin/lib/csv"
import { formatDate, totalSpent } from "#orck/admin/lib/format"
import { TotalSpent } from "#orck/admin/components/total-spent"

const dash = <span className="text-muted-foreground">—</span>

const columns: ColumnDef<Customer, unknown>[] = [
  {
    header: "Username",
    cell: ({ row }) =>
      row.original.contact?.username ? (
        <span className="font-medium">{row.original.contact.username}</span>
      ) : (
        dash
      ),
  },
  {
    header: "Email",
    cell: ({ row }) => row.original.contact?.email || dash,
  },
  {
    header: "Total spent",
    cell: ({ row }) => <TotalSpent customer={row.original} />,
  },
  {
    header: "Created",
    cell: ({ row }) => (
      <span className="text-muted-foreground tabular-nums">
        {formatDate(row.original.created_at)}
      </span>
    ),
  },
]

const VIEWS = [
  ["", "All customers"],
  ["members", "Members"],
] as const

export function CustomersPage() {
  const { toastApiError, adminMutations, adminQueries } = useAdminServices()

  const { text: adminText } = useAdminUI()

  const [params, setParams] = useSearchParams()
  const search = params.get("search") ?? ""
  const members = params.get("members") === "true"
  const filter: CustomerFilter = { search, members }
  const pages = useUrlCursor()
  const [input, setInput] = React.useState(search)
  const navigate = useNavigate()
  const exportCustomers = useMutation(adminMutations.exportCustomers())

  // A new search or view starts at the first page.
  const show = (next: CustomerFilter) => {
    const p = new URLSearchParams()
    if (next.search) p.set("search", next.search)
    if (next.members) p.set("members", "true")
    setParams(p)
  }

  const {
    data,
    isPending: loading,
    isFetching,
    error,
    refetch,
  } = useQuery(adminQueries.customers(filter, pages.size, pages.cursor))

  // Export walks every page of the current filter, not just the visible one.
  const exportCsv = async () => {
    try {
      const rows = await exportCustomers.mutateAsync(filter)
      downloadCsv(
        `customers-${new Date().toISOString().slice(0, 10)}.csv`,
        ["id", "username", "email", "name", "total_spent", "created_at"],
        rows.map((r) => [
          r.id,
          r.contact?.username,
          r.contact?.email,
          r.contact?.name,
          totalSpent(r)
            .map((s) => `${s.amount} ${s.currency}`)
            .join("; "),
          r.created_at,
        ])
      )
    } catch (err) {
      toastApiError(err, "Export customers")
    }
  }

  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h1 className="text-2xl font-semibold tracking-tight">
          <AdminMessage id={"Customers"} />
        </h1>
        <div className="flex w-full flex-wrap items-center gap-3 sm:w-auto">
          <form
            className="relative min-w-0 flex-1 sm:flex-none"
            onSubmit={(e) => {
              e.preventDefault()
              show({ search: input.trim(), members })
            }}
          >
            <HugeiconsIcon
              icon={Search01Icon}
              className="absolute top-1/2 left-2.5 size-4 -translate-y-1/2 text-muted-foreground"
            />
            <Input
              className="w-full pl-8 sm:w-72"
              placeholder={adminText("Search username, email or id")}
              aria-label={adminText("Search customers")}
              value={input}
              onChange={(e) => setInput(e.target.value)}
            />
          </form>
          <Button
            variant="outline"
            size="sm"
            onClick={exportCsv}
            disabled={
              exportCustomers.isPending || loading || !data?.data.length
            }
          >
            <HugeiconsIcon icon={Download01Icon} className="size-4" />
            {exportCustomers.isPending ? "Exporting…" : "Export CSV"}
          </Button>
        </div>
      </div>
      <Tabs
        value={members ? "members" : ""}
        onValueChange={(v) => show({ search, members: v === "members" })}
      >
        <TabsList
          variant="line"
          className="w-full justify-start gap-6 overflow-x-auto rounded-none p-0"
        >
          {VIEWS.map(([value, label]) => (
            <TabsTrigger
              key={value}
              value={value}
              className="h-8 flex-none px-0 after:inset-x-0 after:bottom-0 after:h-0.5 after:bg-primary pointer-coarse:h-10"
            >
              <AdminMessage id={label} />
            </TabsTrigger>
          ))}
        </TabsList>
      </Tabs>
      <DataTable
        columns={columns}
        data={data?.data ?? []}
        loading={loading}
        onRowClick={(row) => navigate(`/customers/${row.id}`)}
        emptyMessage={
          search
            ? "No customers match."
            : members
              ? "No customer holds access now."
              : "No customers yet."
        }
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
