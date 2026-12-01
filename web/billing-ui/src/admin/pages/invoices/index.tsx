import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { useAdminServices } from "#orck/admin/context"
import { useState } from "react"
import { Button } from "#orck/admin/components/ui/button"
import { useQuery } from "@tanstack/react-query"
import { Link, useSearchParams } from "#orck/admin/router"
import type { ColumnDef } from "@tanstack/react-table"
import { CursorPager } from "#orck/admin/components/cursor-pager"
import { DataTable } from "#orck/admin/components/data-table"
import { errorText } from "#orck/admin/lib/error-text"
import {
  StatusBadge,
  statusLabel,
} from "#orck/admin/components/status-badge"
import { Input } from "#orck/admin/components/ui/input"
import { Label } from "#orck/admin/components/ui/label"

import type { Invoice } from "#orck/client/generated/wire"
import type { InvoiceFilters } from "#orck/admin/lib/api/invoice-endpoints"
import { useUrlCursor } from "#orck/admin/lib/cursor-pages"
import {
  customerLabel,
  formatDate,
  formatDay,
  formatNativeAmount,
} from "#orck/admin/lib/format"
import { CustomerSearch } from "#orck/admin/components/customer-search"
import { CustomerName } from "#orck/admin/components/customer-name"

// ORIGINS name what an invoice bills.
const ORIGINS: Record<string, string> = {
  customer: "Purchase",
  subscription: "Subscription",
  usage: "Usage",
  merchant: "Created by you",
}

// Shown is a list's filters as its URL keeps them: the API's, and the
// picked customer's name for its chip.
type Shown = InvoiceFilters & { customer?: string }

// dueAt is when an invoice is owed: a usage invoice's or a renewal's due date.
const dueAt = (invoice: Invoice) =>
  invoice.usage?.due_at ?? invoice.renewal?.due_at ?? null
const columns: ColumnDef<Invoice, unknown>[] = [
  {
    header: "Invoice",
    cell: ({ row }) => (
      <Link className="underline" to={`/invoices/${row.original.id}`}>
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
      <Link to={`/customers/${row.original.customer_id}`}>
        <CustomerName contact={row.original.customer_contact} />
      </Link>
    ),
  },
  {
    header: "Origin",
    cell: ({ row }) =>
      ORIGINS[row.original.origin] ?? statusLabel(row.original.origin),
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
    cell: ({ row }) =>
      row.original.usage
        ? formatNativeAmount(
            row.original.usage.amount_due,
            row.original.currency
          )
        : "—",
  },
  { header: "Due", cell: ({ row }) => formatDate(dueAt(row.original)) },
  { header: "Created", cell: ({ row }) => formatDate(row.original.created_at) },
]
export function InvoicesPage() {
  const { invoiceQueries } = useAdminServices()
  const { text } = useAdminUI()
  const [params, setParams] = useSearchParams()
  const shown: Shown = Object.fromEntries(
    ["customer_id", "customer", "origin", "status", "overdue"].flatMap((key) =>
      params.get(key) ? [[key, params.get(key)!]] : []
    )
  )
  // The chip's name is the console's, not the API's.
  const filters: InvoiceFilters = Object.fromEntries(
    Object.entries(shown).filter(([key]) => key !== "customer")
  )
  const paging = useUrlCursor(25)
  const { data, isPending, isFetching, error } = useQuery(
    invoiceQueries.list(filters, paging.size, paging.cursor)
  )

  return (
    <div className="flex flex-col gap-5">
      <div>
        <h1 className="text-2xl font-semibold tracking-tight">
          <AdminMessage id={"Invoices"} />
        </h1>
        <p className="text-sm text-muted-foreground">
          <AdminMessage
            id={
              "Purchases, subscription renewals and usage billed in arrears: what each owes and how it was paid."
            }
          />
        </p>
      </div>
      <div className="flex flex-wrap items-center gap-3 text-sm">
        <CustomerSearch
          onPick={(c) => {
            const p = new URLSearchParams(params)
            p.set("customer_id", c.id)
            p.set("customer", customerLabel(c.contact))
            p.delete("cursor")
            setParams(p)
          }}
        />
        {shown.customer_id && (
          <span className="inline-flex items-center gap-1 rounded-md bg-muted py-0.5 pr-1 pl-2 font-medium">
            {shown.customer || text("No contact")}
            <Button
              variant="ghost"
              size="sm"
              onClick={() => {
                const p = new URLSearchParams(params)
                p.delete("customer_id")
                p.delete("customer")
                p.delete("cursor")
                setParams(p)
              }}
            >
              <AdminMessage id={"Clear"} />
            </Button>
          </span>
        )}
      </div>
      <InvoiceFiltersForm
        key={JSON.stringify(shown)}
        filters={shown}
        onApply={(next) => {
          const p = new URLSearchParams()
          for (const [key, value] of Object.entries(next)) {
            if (value?.trim()) p.set(key, value.trim())
          }
          setParams(p)
        }}
      />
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
            emptyMessage="No invoices match these filters."
          />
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

function InvoiceFiltersForm({
  filters,
  onApply,
}: {
  filters: Shown
  onApply: (filters: Shown) => void
}) {
  const { id: adminId, text } = useAdminUI()

  const [draft, setDraft] = useState<Shown>(filters)
  const setFilter = (key: string, value: string) =>
    setDraft((old) => ({ ...old, [key]: value }))
  return (
    <form
      className="grid gap-3 @min-[40rem]/page:grid-cols-3"
      onSubmit={(event) => {
        event.preventDefault()
        onApply(draft)
      }}
    >
      <div>
        <Label htmlFor={adminId("invoice-origin")}>
          <AdminMessage id={"Origin"} />
        </Label>
        <select
          id={adminId("invoice-origin")}
          className="h-9 w-full rounded-md border bg-background px-2"
          value={draft.origin ?? ""}
          onChange={(e) => setFilter("origin", e.target.value)}
        >
          <option value="">
            <AdminMessage id={"All origins"} />
          </option>
          {Object.entries(ORIGINS).map(([origin, label]) => (
            <option key={origin} value={origin}>
              {text(label)}
            </option>
          ))}
        </select>
      </div>
      <div>
        <Label htmlFor={adminId("invoice-status")}>
          <AdminMessage id={"Status"} />
        </Label>
        <select
          id={adminId("invoice-status")}
          className="h-9 w-full rounded-md border bg-background px-2"
          value={draft.status ?? ""}
          onChange={(e) => setFilter("status", e.target.value)}
        >
          <option value="">
            <AdminMessage id={"All statuses"} />
          </option>
          {[
            "open",
            "processing",
            "complete",
            "canceled",
            "expired",
            "void",
            "uncollectible",
          ].map((status) => (
            <option key={status} value={status}>
              {text(statusLabel(status))}
            </option>
          ))}
        </select>
      </div>
      <label className="flex items-center gap-2 text-sm @min-[40rem]/page:col-span-3">
        <input
          type="checkbox"
          checked={draft.overdue === "true"}
          onChange={(e) => setFilter("overdue", e.target.checked ? "true" : "")}
        />
        <AdminMessage id={"Overdue only: still owed past the due date"} />
      </label>
      <div className="flex flex-wrap gap-2 @min-[40rem]/page:col-span-3">
        <Button type="submit">
          <AdminMessage id={"Apply filters"} />
        </Button>
        <Button
          type="button"
          variant="outline"
          onClick={() => {
            setDraft({})
            onApply({})
          }}
        >
          <AdminMessage id={"Clear filters"} />
        </Button>
      </div>
    </form>
  )
}
