import { AdminMessage, useAdminUI } from "#orba/ui-context"
import { useAdminServices } from "#orba/context"
import * as React from "react"
import { useQuery } from "@tanstack/react-query"
import { Link, useSearchParams } from "#orba/router"
import type { ColumnDef } from "@tanstack/react-table"

import { CursorPager } from "#orba/components/cursor-pager"
import { CustomerSearch } from "#orba/components/customer-search"
import { DataTable } from "#orba/components/data-table"
import { StatusBadge } from "#orba/components/status-badge"
import { Badge } from "#orba/components/ui/badge"
import { Button } from "#orba/components/ui/button"
import { Input } from "#orba/components/ui/input"
import { Label } from "#orba/components/ui/label"
import {
  Sheet,
  SheetContent,
  SheetDescription,
  SheetHeader,
  SheetTitle,
} from "#orba/components/ui/sheet"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orba/components/ui/table"
import { useAdminArea, useAdminUpdates } from "#orba/lib/capabilities"
import { useUrlCursor } from "#orba/lib/cursor-pages"
import { errorText } from "#orba/lib/error-text"
import {
  customerLabel,
  formatDate,
  formatScaledAmount,
  isZeroDecimal,
  shortId,
  type UnitScales,
} from "#orba/lib/format"
import type { CreditNote } from "@openrails/billing-ui/wire"
import {
  IssueCreditNoteDialog,
  creditNoteReasonLabel,
  useMerchantUnitScales,
} from "./issue-credit-note-dialog"

function AllocationBadges({
  cn,
  unitScales,
}: {
  cn: CreditNote
  unitScales: UnitScales
}) {
  const fmt = (amt: string) => formatScaledAmount(amt, cn.currency, unitScales)
  const parts: React.ReactNode[] = []
  if (!isZeroDecimal(cn.refund_amount)) {
    parts.push(
      <span key="refund" className="inline-flex items-center gap-1">
        <Badge variant="outline" className="tabular-nums">
          Refund {fmt(cn.refund_amount)}
        </Badge>
        {cn.refund_status && <StatusBadge status={cn.refund_status} />}
      </span>
    )
  }
  if (!isZeroDecimal(cn.credit_amount)) {
    parts.push(
      <Badge key="credit" variant="outline" className="tabular-nums">
        Credit {fmt(cn.credit_amount)}
      </Badge>
    )
  }
  if (!isZeroDecimal(cn.applied_to_invoice_amount)) {
    parts.push(
      <Badge key="applied" variant="outline" className="tabular-nums">
        Applied {fmt(cn.applied_to_invoice_amount)}
      </Badge>
    )
  }
  if (!isZeroDecimal(cn.out_of_band_amount)) {
    parts.push(
      <Badge key="oob" variant="outline" className="tabular-nums">
        Out of band {fmt(cn.out_of_band_amount)}
      </Badge>
    )
  }
  if (parts.length === 0) {
    return <span className="text-muted-foreground">—</span>
  }
  return <div className="flex flex-wrap items-center gap-1">{parts}</div>
}

export function CreditNotesPage() {
  return useAdminArea() ? <CreditNotesView /> : null
}

function CreditNotesView() {
  const { adminQueries } = useAdminServices()
  const { text } = useAdminUI()
  const canUpdate = useAdminUpdates()
  const unitScales = useMerchantUnitScales()

  const [params, setParams] = useSearchParams()
  const invoiceId = params.get("invoice_id") ?? ""
  const customerId = params.get("customer_id") ?? ""
  const customerName = params.get("customer") ?? ""

  const paging = useUrlCursor(25)
  const listQuery = useQuery(
    adminQueries.creditNotes(
      {
        invoice_id: invoiceId || undefined,
        customer_id: customerId || undefined,
      },
      paging.size,
      paging.cursor
    )
  )

  const [selected, setSelected] = React.useState<CreditNote | null>(null)
  const [issueOpen, setIssueOpen] = React.useState(false)

  const columns: ColumnDef<CreditNote, unknown>[] = [
    {
      header: "Credit note",
      cell: ({ row }) => (
        <button
          type="button"
          className="font-mono text-sm font-medium underline underline-offset-2"
          onClick={() => setSelected(row.original)}
        >
          {row.original.number}
        </button>
      ),
    },
    {
      header: "Invoice",
      cell: ({ row }) => (
        <Link className="underline" to={`/invoices/${row.original.invoice_id}`}>
          #{row.original.invoice_number}
        </Link>
      ),
    },
    {
      header: "Customer",
      cell: ({ row }) => (
        <Link
          className="font-mono text-xs underline"
          to={`/customers/${row.original.customer_id}`}
        >
          {shortId(row.original.customer_id, 14)}
        </Link>
      ),
    },
    {
      header: "Reason",
      cell: ({ row }) => text(creditNoteReasonLabel(row.original.reason)),
    },
    {
      header: "Total",
      cell: ({ row }) => (
        <span className="font-medium tabular-nums">
          {formatScaledAmount(
            row.original.total,
            row.original.currency,
            unitScales
          )}
        </span>
      ),
    },
    {
      header: "Allocations",
      cell: ({ row }) => (
        <AllocationBadges cn={row.original} unitScales={unitScales} />
      ),
    },
    {
      header: "Issued",
      cell: ({ row }) => formatDate(row.original.issued_at),
    },
  ]

  return (
    <div className="flex flex-col gap-5">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div>
          <h1 className="text-2xl font-semibold tracking-tight">
            <AdminMessage id="Credit notes" />
          </h1>
          <p className="text-sm text-muted-foreground">
            <AdminMessage id="Immutable credit notes adjusting finalized invoices across cash refunds, wallet credit, invoice reductions, and out-of-band settlement." />
          </p>
        </div>
        {canUpdate && (
          <Button type="button" onClick={() => setIssueOpen(true)}>
            <AdminMessage id="Issue credit note" />
          </Button>
        )}
      </div>

      <div className="flex flex-wrap items-center gap-3 text-sm">
        <CustomerSearch
          onPick={(c) => {
            const p = new URLSearchParams(params)
            p.set("customer_id", c.id)
            p.set("customer", customerLabel(c.contact))
            p.delete("cursor")
            setParams(p, { replace: true, state: { cursors: {} } })
          }}
        />
        {customerId && (
          <span className="inline-flex items-center gap-1 rounded-md bg-muted py-0.5 pr-1 pl-2 font-medium">
            {customerName || shortId(customerId, 14)}
            <Button
              variant="ghost"
              size="sm"
              onClick={() => {
                const p = new URLSearchParams(params)
                p.delete("customer_id")
                p.delete("customer")
                p.delete("cursor")
                setParams(p, { replace: true, state: { cursors: {} } })
              }}
            >
              <AdminMessage id="Clear" />
            </Button>
          </span>
        )}
      </div>

      <CreditNoteInvoiceFilterForm
        key={invoiceId}
        invoiceId={invoiceId}
        hasFilters={Boolean(invoiceId || customerId)}
        onApply={(nextInvoiceId) => {
          const p = new URLSearchParams(params)
          if (nextInvoiceId) p.set("invoice_id", nextInvoiceId)
          else p.delete("invoice_id")
          p.delete("cursor")
          setParams(p, { replace: true, state: { cursors: {} } })
        }}
        onClear={() =>
          setParams(new URLSearchParams(), {
            replace: true,
            state: { cursors: {} },
          })
        }
      />

      {listQuery.error ? (
        <p role="alert" className="text-sm text-destructive">
          {errorText(listQuery.error).text}
        </p>
      ) : (
        <>
          <DataTable
            columns={columns}
            data={listQuery.data?.data ?? []}
            loading={listQuery.isPending}
            emptyMessage="No credit notes match these filters."
          />
          <CursorPager
            pages={paging}
            rows={listQuery.data?.data?.length ?? 0}
            nextCursor={listQuery.data?.next_cursor}
            busy={listQuery.isFetching}
          />
        </>
      )}

      <CreditNoteDetailSheet
        creditNote={selected}
        unitScales={unitScales}
        onClose={() => setSelected(null)}
      />

      {canUpdate && (
        <IssueCreditNoteDialog
          open={issueOpen}
          onOpenChange={setIssueOpen}
          onCreated={(created) => setSelected(created)}
        />
      )}
    </div>
  )
}

function CreditNoteInvoiceFilterForm({
  invoiceId,
  hasFilters,
  onApply,
  onClear,
}: {
  invoiceId: string
  hasFilters: boolean
  onApply: (nextInvoiceId: string) => void
  onClear: () => void
}) {
  const { id: adminId } = useAdminUI()
  const [invoiceDraft, setInvoiceDraft] = React.useState(invoiceId)

  return (
    <form
      className="flex flex-wrap items-end gap-3"
      onSubmit={(e) => {
        e.preventDefault()
        onApply(invoiceDraft.trim())
      }}
    >
      <div className="grid gap-1.5">
        <Label htmlFor={adminId("cn-filter-invoice")}>
          <AdminMessage id="Invoice ID" />
        </Label>
        <Input
          id={adminId("cn-filter-invoice")}
          value={invoiceDraft}
          onChange={(e) => setInvoiceDraft(e.target.value)}
          placeholder="inv_..."
          className="w-64 font-mono text-xs"
        />
      </div>
      <Button type="submit" size="sm">
        <AdminMessage id="Apply filters" />
      </Button>
      {hasFilters && (
        <Button type="button" size="sm" variant="outline" onClick={onClear}>
          <AdminMessage id="Clear filters" />
        </Button>
      )}
    </form>
  )
}

function CreditNoteDetailSheet({
  creditNote,
  unitScales,
  onClose,
}: {
  creditNote: CreditNote | null
  unitScales: UnitScales
  onClose: () => void
}) {
  const { adminQueries } = useAdminServices()
  const { text } = useAdminUI()

  const detailQuery = useQuery({
    ...adminQueries.creditNote(creditNote?.id ?? ""),
    initialData: creditNote ?? undefined,
    enabled: Boolean(creditNote?.id),
  })
  const cn = detailQuery.data ?? creditNote
  const fmt = (amt: string, cur: string) =>
    formatScaledAmount(amt, cur, unitScales)

  return (
    <Sheet
      open={creditNote !== null}
      onOpenChange={(open) => {
        if (!open) onClose()
      }}
    >
      <SheetContent
        side="right"
        className="w-full overflow-y-auto sm:max-w-xl"
      >
        {cn && (
          <>
            <SheetHeader>
              <SheetTitle className="font-mono">{cn.number}</SheetTitle>
              <SheetDescription>
                <AdminMessage id="Issued " />
                {formatDate(cn.issued_at)} ·{" "}
                {text(creditNoteReasonLabel(cn.reason))}
              </SheetDescription>
            </SheetHeader>

            <div className="flex flex-col gap-5 px-4 pb-6 text-sm">
              <dl className="grid grid-cols-2 gap-3 rounded-md border p-3 text-xs">
                <div>
                  <dt className="text-muted-foreground">
                    <AdminMessage id="Invoice" />
                  </dt>
                  <dd className="mt-0.5 font-medium">
                    <Link
                      className="underline"
                      to={`/invoices/${cn.invoice_id}`}
                    >
                      #{cn.invoice_number}
                    </Link>
                  </dd>
                </div>
                <div>
                  <dt className="text-muted-foreground">
                    <AdminMessage id="Customer" />
                  </dt>
                  <dd className="mt-0.5 font-mono">
                    <Link
                      className="underline"
                      to={`/customers/${cn.customer_id}`}
                    >
                      {shortId(cn.customer_id, 18)}
                    </Link>
                  </dd>
                </div>
                <div>
                  <dt className="text-muted-foreground">
                    <AdminMessage id="Reason" />
                  </dt>
                  <dd className="mt-0.5">
                    {text(creditNoteReasonLabel(cn.reason))}
                  </dd>
                </div>
                <div>
                  <dt className="text-muted-foreground">
                    <AdminMessage id="Currency" />
                  </dt>
                  <dd className="mt-0.5 font-medium">{cn.currency}</dd>
                </div>
                {cn.memo && (
                  <div className="col-span-2">
                    <dt className="text-muted-foreground">
                      <AdminMessage id="Memo" />
                    </dt>
                    <dd className="mt-0.5 whitespace-pre-wrap">{cn.memo}</dd>
                  </div>
                )}
              </dl>

              <div className="grid gap-2">
                <h3 className="text-xs font-semibold tracking-wide text-muted-foreground uppercase">
                  <AdminMessage id="Totals" />
                </h3>
                <dl className="grid grid-cols-2 gap-2 rounded-md border p-3 text-xs">
                  <div>
                    <dt className="text-muted-foreground">
                      <AdminMessage id="Subtotal" />
                    </dt>
                    <dd className="mt-0.5 font-medium tabular-nums">
                      {fmt(cn.subtotal, cn.currency)}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-muted-foreground">
                      <AdminMessage id="Exclusive tax" />
                    </dt>
                    <dd className="mt-0.5 font-medium tabular-nums">
                      {fmt(cn.tax_amount, cn.currency)}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-muted-foreground">
                      <AdminMessage id="Inclusive tax" />
                    </dt>
                    <dd className="mt-0.5 font-medium tabular-nums">
                      {fmt(cn.tax_inclusive_amount, cn.currency)}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-muted-foreground">
                      <AdminMessage id="Total" />
                    </dt>
                    <dd className="mt-0.5 text-sm font-semibold tabular-nums">
                      {fmt(cn.total, cn.currency)}
                    </dd>
                  </div>
                </dl>
              </div>

              <div className="grid gap-2">
                <h3 className="text-xs font-semibold tracking-wide text-muted-foreground uppercase">
                  <AdminMessage id="Allocations" />
                </h3>
                <dl className="grid grid-cols-2 gap-2 rounded-md border p-3 text-xs">
                  <div>
                    <dt className="text-muted-foreground">
                      <AdminMessage id="Cash refund" />
                    </dt>
                    <dd className="mt-0.5 flex flex-wrap items-center gap-1.5 font-medium tabular-nums">
                      <span>{fmt(cn.refund_amount, cn.currency)}</span>
                      {cn.refund_status && (
                        <StatusBadge status={cn.refund_status} />
                      )}
                      {cn.refund_payment_id && (
                        <Link
                          className="font-mono text-[11px] underline"
                          to={`/payments/${cn.refund_payment_id}`}
                        >
                          {shortId(cn.refund_payment_id, 12)}
                        </Link>
                      )}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-muted-foreground">
                      <AdminMessage id="Wallet credit" />
                    </dt>
                    <dd className="mt-0.5 font-medium tabular-nums">
                      {fmt(cn.credit_amount, cn.currency)}
                      {cn.wallet_grant_id && (
                        <span className="block font-mono text-[11px] text-muted-foreground">
                          {shortId(cn.wallet_grant_id, 14)}
                        </span>
                      )}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-muted-foreground">
                      <AdminMessage id="Applied to invoice" />
                    </dt>
                    <dd className="mt-0.5 font-medium tabular-nums">
                      {fmt(cn.applied_to_invoice_amount, cn.currency)}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-muted-foreground">
                      <AdminMessage id="Out of band" />
                    </dt>
                    <dd className="mt-0.5 font-medium tabular-nums">
                      {fmt(cn.out_of_band_amount, cn.currency)}
                    </dd>
                  </div>
                </dl>
              </div>

              <div className="grid gap-2">
                <h3 className="text-xs font-semibold tracking-wide text-muted-foreground uppercase">
                  <AdminMessage id="Lines" />
                </h3>
                <div className="overflow-x-auto rounded-md border">
                  <Table>
                    <TableHeader>
                      <TableRow>
                        <TableHead>
                          <AdminMessage id="Description" />
                        </TableHead>
                        <TableHead>
                          <AdminMessage id="Qty" />
                        </TableHead>
                        <TableHead className="text-right">
                          <AdminMessage id="Amount" />
                        </TableHead>
                        <TableHead className="text-right">
                          <AdminMessage id="Tax" />
                        </TableHead>
                      </TableRow>
                    </TableHeader>
                    <TableBody>
                      {cn.lines.map((line) => (
                        <TableRow key={line.id}>
                          <TableCell className="text-xs">
                            <span className="font-medium">
                              {line.description}
                            </span>
                            <span className="block text-muted-foreground">
                              {line.type === "invoice_line_item"
                                ? text("Invoice line")
                                : text("Custom line")}
                            </span>
                          </TableCell>
                          <TableCell className="text-xs tabular-nums">
                            {line.quantity ?? "—"}
                          </TableCell>
                          <TableCell className="text-right text-xs tabular-nums">
                            {fmt(line.amount, cn.currency)}
                          </TableCell>
                          <TableCell className="text-right text-xs tabular-nums">
                            {fmt(line.tax_amount, cn.currency)}
                            {!isZeroDecimal(line.tax_inclusive_amount) && (
                              <span className="block text-[11px] text-muted-foreground">
                                {fmt(line.tax_inclusive_amount, cn.currency)}{" "}
                                incl.
                              </span>
                            )}
                          </TableCell>
                        </TableRow>
                      ))}
                    </TableBody>
                  </Table>
                </div>
              </div>
            </div>
          </>
        )}
      </SheetContent>
    </Sheet>
  )
}
