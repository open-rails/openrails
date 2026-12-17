import { useAdminUI } from "#orba/ui-context"
import { useAdminServices } from "#orba/context"
import { HugeiconsIcon } from "@hugeicons/react"
import { Cancel01Icon } from "@hugeicons/core-free-icons"
import { useState } from "react"
import { Button } from "#orba/components/ui/button"
import { keepPreviousData, useQuery } from "@tanstack/react-query"
import { Link, useNavigate, useSearchParams } from "#orba/router"
import type { ColumnDef } from "@tanstack/react-table"
import { CursorPager } from "#orba/components/cursor-pager"
import { DataTable } from "#orba/components/data-table"
import { errorText } from "#orba/lib/error-text"
import { StatusBadge, statusLabel } from "#orba/components/status-badge"
import { Label } from "#orba/components/ui/label"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "#orba/components/ui/select"
import { Switch } from "#orba/components/ui/switch"

import type { Invoice } from "#orck/wire"
import type { InvoiceFilters } from "#orba/lib/api/invoice-endpoints"
import { useUrlCursor } from "#orba/lib/cursor-pages"
import { scanFilteredPage } from "#orba/lib/filtered-pages"
import {
  customerLabel,
  formatDate,
  formatDay,
  formatNativeAmount,
  isPositiveDecimal,
} from "#orba/lib/format"
import { CustomerSearch } from "#orba/components/customer-search"
import { CustomerName } from "#orba/components/customer-name"

// ORIGINS name what an invoice bills.
const ORIGINS: Record<string, string> = {
  imported: "Imported",
  checkout: "Purchase",
  subscription: "Subscription",
  usage: "Usage",
  merchant: "Created by you",
}

const STATUSES = ["draft", "open", "paid", "void", "uncollectible"] as const

// invoiceOriginLabel names what an invoice bills, distinguishing imported or
// provider-collected rows from invoices created directly by the merchant.
export function invoiceOriginLabel(
  invoice: Pick<Invoice, "origin" | "source" | "collection_owner">
): string {
  const sourceKind = invoice.source?.kind ?? ""
  if (sourceKind === "import_payment" || sourceKind.startsWith("import_")) {
    return "Imported"
  }
  if (invoice.origin === "merchant" && invoice.collection_owner === "provider") {
    return "Provider"
  }
  return ORIGINS[invoice.origin] ?? statusLabel(invoice.origin)
}

// matchesOriginFilter aligns the Origin dropdown with invoiceOriginLabel so
// "Imported" filters imported invoices and "Purchase"/"Created by you" never
// leak imported rows under the wrong label.
export function matchesOriginFilter(
  invoice: Pick<Invoice, "origin" | "source" | "collection_owner">,
  originFilter?: string
): boolean {
  if (!originFilter) return true
  const label = invoiceOriginLabel(invoice)
  if (originFilter === "imported") return label === "Imported"
  const expected = ORIGINS[originFilter]
  return expected ? label === expected : invoice.origin === originFilter
}

// Shown is a list's filters as its URL keeps them: the API's, and the
// picked customer's name for its chip.
type Shown = InvoiceFilters & { customer?: string }

// dueAt is when an invoice is owed: its due date, or its usage/renewal due date.
const dueAt = (invoice: Invoice) =>
  invoice.due_at ?? invoice.usage?.due_at ?? invoice.renewal?.due_at ?? null
const columns: ColumnDef<Invoice, unknown>[] = [
  {
    header: "Invoice",
    cell: ({ row }) => (
      <Link
        className="underline"
        to={`/invoices/${row.original.id}`}
        onClick={(e) => e.stopPropagation()}
      >
        {row.original.number != null
          ? `#${row.original.number}`
          : row.original.lines[0]?.description ||
            formatDay(row.original.created_at)}
      </Link>
    ),
  },
  {
    header: "Customer",
    cell: ({ row }) => (
      <Link
        className="underline-offset-2 hover:underline"
        to={`/customers/${row.original.customer_id}`}
        onClick={(e) => e.stopPropagation()}
      >
        <CustomerName contact={row.original.customer_contact} />
      </Link>
    ),
  },
  {
    header: "Origin",
    cell: ({ row }) => invoiceOriginLabel(row.original),
  },
  {
    header: "Status",
    cell: ({ row }) => (
      <span className="flex gap-1">
        <StatusBadge status={row.original.status} />
        {/* Past grace: the customer's new usage in this currency is refused. */}
        {row.original.usage?.delinquent && <StatusBadge status="delinquent" />}
      </span>
    ),
  },
  {
    header: "Total",
    cell: ({ row }) =>
      formatNativeAmount(row.original.total, row.original.currency),
  },
  {
    header: "Unpaid",
    cell: ({ row }) => {
      const unpaid = row.original.amount_due ?? row.original.usage?.amount_due
      return unpaid && isPositiveDecimal(unpaid)
        ? formatNativeAmount(unpaid, row.original.currency)
        : "—"
    },
  },
  { header: "Due", cell: ({ row }) => formatDate(dueAt(row.original)) },
  { header: "Created", cell: ({ row }) => formatDate(row.original.created_at) },
]

export function InvoicesPage() {
  const { invoiceQueries, listInvoices, queryRoot } = useAdminServices()
  const { id: adminId } = useAdminUI()
  const navigate = useNavigate()
  const [params, setParams] = useSearchParams()
  const [searchKey, setSearchKey] = useState(0)

  const shown: Shown = Object.fromEntries(
    ["customer_id", "customer", "origin", "status", "overdue"].flatMap((key) =>
      params.get(key) ? [[key, params.get(key)!]] : []
    )
  )
  const hasFilters = Boolean(
    shown.customer_id || shown.origin || shown.status || shown.overdue
  )
  const originFilter = shown.origin
  // The server filters "imported" by source kind. "checkout" and "merchant"
  // still drop imported or provider rows here, so the Origin filter matches
  // the displayed Origin column 1-to-1.
  const clientOriginScan =
    originFilter === "checkout" || originFilter === "merchant"
  // The chip's name is the console's, not the API's.
  const apiFilters: InvoiceFilters = Object.fromEntries(
    Object.entries(shown).flatMap(([key, value]) =>
      key === "customer"
        ? []
        : key === "origin" && value === "imported"
          ? [["imported", "true"]]
          : [[key, value]]
    )
  )
  const paging = useUrlCursor(25)
  const directQuery = useQuery({
    ...invoiceQueries.list(apiFilters, paging.size, paging.cursor),
    enabled: !clientOriginScan,
  })
  const scannedQuery = useQuery({
    queryKey: [
      ...queryRoot(),
      "invoices",
      "origin-filtered",
      {
        originFilter,
        apiFilters,
        limit: paging.size,
        cursor: paging.cursor,
      },
    ],
    queryFn: async ({ signal }) =>
      scanFilteredPage(
        (limit, cursor) => listInvoices(apiFilters, { limit, cursor }, signal),
        (item) => matchesOriginFilter(item, originFilter),
        {
          pageSize: paging.size,
          cursor: paging.cursor || undefined,
          batchLimit: 200,
          maxScans: 25,
        }
      ),
    enabled: clientOriginScan,
    placeholderData: keepPreviousData,
    meta: { errorAction: "Load invoices" },
  })
  const { data, isPending, isFetching, error } = clientOriginScan
    ? scannedQuery
    : directQuery
  // A browser scan that stopped early has not checked older invoices.
  const partial = clientOriginScan && scannedQuery.data?.partial === true

  const setFilters = (updates: Record<string, string>) => {
    const p = new URLSearchParams(params)
    for (const [key, value] of Object.entries(updates)) {
      if (value) p.set(key, value)
      else p.delete(key)
    }
    p.delete("cursor")
    setParams(p)
  }

  const clearAll = () => {
    setSearchKey((k) => k + 1)
    setParams(new URLSearchParams())
  }

  const originItems = [
    { value: "all", label: "All origins" },
    ...Object.entries(ORIGINS).map(([value, label]) => ({ value, label })),
  ]
  const statusItems = [
    { value: "all", label: "All statuses" },
    ...STATUSES.map((status) => ({ value: status, label: statusLabel(status) })),
  ]

  return (
    <div className="flex flex-col gap-5">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 className="text-2xl font-semibold tracking-tight">Invoices</h1>
          <p className="text-sm text-muted-foreground">
            Purchases, subscription renewals and usage billed in arrears: what
            each owes and how it was paid.
          </p>
        </div>
        <CustomerSearch
          key={searchKey}
          onPick={(c) =>
            setFilters({
              customer_id: c.id,
              customer: customerLabel(c.contact),
            })
          }
        />
      </div>

      <div className="flex flex-wrap items-center gap-3 text-sm">
        <Select
          items={originItems}
          value={shown.origin || "all"}
          onValueChange={(value) =>
            setFilters({ origin: !value || value === "all" ? "" : value })
          }
        >
          <SelectTrigger
            id={adminId("invoice-origin")}
            className="w-44"
            aria-label="Origin"
          >
            <SelectValue placeholder="All origins" />
          </SelectTrigger>
          <SelectContent>
            {originItems.map((item) => (
              <SelectItem key={item.value} value={item.value}>
                {item.label}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>

        <Select
          items={statusItems}
          value={shown.status || "all"}
          onValueChange={(value) =>
            setFilters({ status: !value || value === "all" ? "" : value })
          }
        >
          <SelectTrigger
            id={adminId("invoice-status")}
            className="w-40"
            aria-label="Status"
          >
            <SelectValue placeholder="All statuses" />
          </SelectTrigger>
          <SelectContent>
            {statusItems.map((item) => (
              <SelectItem key={item.value} value={item.value}>
                {item.label}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>

        <div className="flex items-center gap-2">
          <Switch
            id={adminId("invoice-overdue")}
            checked={shown.overdue === "true"}
            onCheckedChange={(checked) =>
              setFilters({ overdue: checked ? "true" : "" })
            }
          />
          <Label
            htmlFor={adminId("invoice-overdue")}
            className="cursor-pointer font-normal"
          >
            Overdue only
          </Label>
        </div>

        {shown.customer_id && (
          <span className="inline-flex items-center gap-1 rounded-md bg-muted py-0.5 pr-1 pl-2 font-medium">
            <span className="text-muted-foreground">Customer</span>
            <span>{shown.customer || "No contact"}</span>
            <Button
              type="button"
              variant="ghost"
              size="icon"
              className="size-5"
              aria-label="Clear customer filter"
              onClick={() => {
                setSearchKey((k) => k + 1)
                setFilters({ customer_id: "", customer: "" })
              }}
            >
              <HugeiconsIcon icon={Cancel01Icon} className="size-3" />
            </Button>
          </span>
        )}

        {hasFilters && (
          <Button
            type="button"
            variant="ghost"
            size="sm"
            onClick={clearAll}
          >
            Clear
          </Button>
        )}
      </div>

      {error ? (
        <p role="alert" className="text-destructive">
          {errorText(error).text}
        </p>
      ) : (
        <>
          <DataTable
            columns={columns}
            data={data?.data ?? []}
            loading={isPending}
            onRowClick={(row) => navigate(`/invoices/${row.id}`)}
            emptyMessage={
              partial
                ? "No matches among the invoices checked so far."
                : hasFilters
                  ? "No invoices match these filters."
                  : "No invoices yet."
            }
          />
          {partial ? (
            <p
              data-testid="invoices-partial"
              className="text-xs text-muted-foreground"
            >
              Older invoices haven't been checked yet. Next continues the
              search.
            </p>
          ) : null}
          <CursorPager
            pages={paging}
            rows={data?.data?.length ?? 0}
            nextCursor={data?.next_cursor}
            busy={isFetching}
          />
        </>
      )}
    </div>
  )
}
