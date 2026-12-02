import { useQuery } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"

import { CursorPager } from "#orck/admin/components/cursor-pager"
import { CustomerName } from "#orck/admin/components/customer-name"
import { DataTable } from "#orck/admin/components/data-table"
import { MissingRecord } from "#orck/admin/components/missing-record"
import { StatusBadge, statusLabel } from "#orck/admin/components/status-badge"
import { useAdminServices } from "#orck/admin/context"
import { useUrlCursor } from "#orck/admin/lib/cursor-pages"
import { errorText } from "#orck/admin/lib/error-text"
import { formatDate, formatNativeAmount } from "#orck/admin/lib/format"
import { Link, useParams, useSearchParams } from "#orck/admin/router"
import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import {
  Card,
  CardContent,
  CardHeader,
  CardTitle,
} from "#orck/admin/components/ui/card"
import type { CheckoutFacts, CheckoutSession } from "#orck/client/generated/wire"

const customer = (session: CheckoutSession) => (
  <Link className="underline" to={`/customers/${session.customer_id}`}>
    <CustomerName contact={session.customer_contact} />
  </Link>
)

const columns: ColumnDef<CheckoutSession, unknown>[] = [
  {
    header: "Checkout",
    cell: ({ row }) => (
      <Link className="underline" to={`/checkout-sessions/${row.original.id}`}>
        {row.original.lines[0]?.description || formatDate(row.original.created_at)}
      </Link>
    ),
  },
  { header: "Customer", cell: ({ row }) => customer(row.original) },
  { header: "Status", cell: ({ row }) => <StatusBadge status={row.original.status} /> },
  { header: "Total", cell: ({ row }) => formatNativeAmount(row.original.total, row.original.currency) },
  { header: "Created", cell: ({ row }) => formatDate(row.original.created_at) },
  { header: "Expires", cell: ({ row }) => formatDate(row.original.expires_at) },
]

export function CheckoutSessionsPage() {
  const { invoiceQueries } = useAdminServices()
  const { text } = useAdminUI()
  const [params, setParams] = useSearchParams()
  const status = params.get("status") ?? ""
  const origin = params.get("origin") ?? ""
  const customerId = params.get("customer_id") ?? undefined
  const paging = useUrlCursor(25)
  const sessions = useQuery(
    invoiceQueries.checkoutSessions(
      { status: status || undefined, origin: origin || undefined, customer_id: customerId },
      paging.size,
      paging.cursor
    )
  )
  const setFilter = (key: string, value: string) => {
    const next = new URLSearchParams(params)
    if (value) next.set(key, value)
    else next.delete(key)
    next.delete("cursor")
    setParams(next)
  }

  return (
    <div className="flex flex-col gap-5">
      <h1 className="text-2xl font-semibold tracking-tight">
        <AdminMessage id="Checkout sessions" />
      </h1>
      <div className="flex flex-wrap gap-3 text-sm">
        <label className="flex items-center gap-2">
          <AdminMessage id="Status" />
          <select
            className="rounded-md border bg-background px-2 py-1"
            value={status}
            onChange={(event) => setFilter("status", event.target.value)}
          >
            <option value="">{text("All statuses")}</option>
            {["open", "complete", "expired"].map((state) => (
              <option value={state} key={state}>{statusLabel(state)}</option>
            ))}
          </select>
        </label>
        <label className="flex items-center gap-2">
          <AdminMessage id="Origin" />
          <select
            className="rounded-md border bg-background px-2 py-1"
            value={origin}
            onChange={(event) => setFilter("origin", event.target.value)}
          >
            <option value="">{text("All origins")}</option>
            <option value="customer">{text("Customer")}</option>
            <option value="merchant">{text("Merchant")}</option>
          </select>
        </label>
      </div>
      {sessions.error ? (
        <p role="alert" className="text-destructive">{errorText(sessions.error).text}</p>
      ) : (
        <>
          <DataTable
            columns={columns}
            data={sessions.data?.data ?? []}
            loading={sessions.isPending}
            emptyMessage="No checkout sessions match these filters."
          />
          <CursorPager
            pages={paging}
            rows={sessions.data?.data.length ?? 0}
            nextCursor={sessions.data?.next_cursor}
            busy={sessions.isFetching}
          />
        </>
      )}
    </div>
  )
}

export function CheckoutSessionDetailPage() {
  const { invoiceQueries } = useAdminServices()
  const { text } = useAdminUI()
  const { id = "" } = useParams()
  const { data: session, isPending, error } = useQuery(invoiceQueries.checkoutSession(id))
  if (isPending) return <p><AdminMessage id="Loading checkout…" /></p>
  if (!session)
    return (
      <MissingRecord
        title="Checkout not found"
        error={error}
        back="/checkout-sessions"
        backLabel="Checkout sessions"
      />
    )

  const dates = [
    ["Created", session.created_at],
    ["Expires", session.expires_at],
    ["Opened", session.facts?.opened_at],
    ["Submitted", session.facts?.submitted_at],
    ["Completed", session.completed_at],
  ] as const
  return (
    <div className="flex flex-col gap-5">
      <Link to="/checkout-sessions" className="text-sm underline">
        <AdminMessage id="← Checkout sessions" />
      </Link>
      <div className="flex flex-wrap items-center gap-3">
        <h1 className="text-2xl font-semibold tracking-tight">{session.lines[0]?.description || text("Checkout session")}</h1>
        <StatusBadge status={session.status} />
      </div>
      <p className="text-sm">{customer(session)} · {statusLabel(session.origin)}</p>
      {session.invoice_id && (
        <Link to={`/invoices/${session.invoice_id}`} className="text-sm underline">
          <AdminMessage id="View paid invoice" />
        </Link>
      )}
      <dl className="grid grid-cols-2 gap-3 text-sm sm:grid-cols-3">
        {dates.flatMap(([label, value]) => value ? [
          <div key={label}>
            <dt className="text-muted-foreground">{text(label)}</dt>
            <dd>{formatDate(value)}</dd>
          </div>,
        ] : [])}
      </dl>
      <div className="rounded-md border p-4 text-sm">
        {session.lines.map((line, index) => (
          <div className="flex items-center justify-between gap-4 py-2" key={index}>
            <span>{line.description}{line.quantity && line.quantity > 1 ? ` × ${line.quantity}` : ""}</span>
            <span>{formatNativeAmount(line.amount, session.currency)}</span>
          </div>
        ))}
        <div className="flex items-center justify-between border-t pt-3 font-semibold">
          <AdminMessage id="Total" />
          {formatNativeAmount(session.total, session.currency)}
        </div>
      </div>
      {session.payment.last_payment_error && (
        <p className="text-sm text-destructive">{session.payment.last_payment_error.message}</p>
      )}
      {session.facts && <CheckoutFactsCard checkout={session.facts} />}
    </div>
  )
}

// What OpenRails recorded of a checkout: the customer's purchase number,
// where they are and the merchant's attribution; the dates above say how far
// they got.
function CheckoutFactsCard({ checkout }: { checkout: CheckoutFacts }) {
  const a = checkout.attribution
  const attribution = [a.source, a.medium, a.campaign, a.term, a.content, a.referrer, a.affiliate]
    .filter(Boolean)
    .join(" · ")
  return (
    <Card>
      <CardHeader>
        <CardTitle>
          <AdminMessage id={"Checkout"} />
        </CardTitle>
      </CardHeader>
      <CardContent className="grid gap-3 text-sm @min-[40rem]/page:grid-cols-2">
        <p>
          <AdminMessage id={"Customer type: "} />
          {checkout.customer_type}
        </p>
        <p>
          <AdminMessage id={"Purchase number: "} />
          {checkout.purchase_number}
        </p>
        <p>
          <AdminMessage id={"Country: "} />
          {checkout.country
            ? `${checkout.country} (${checkout.country_source})`
            : "—"}
        </p>
        <p>
          <AdminMessage id={"Language: "} />
          {checkout.language ?? "—"}
        </p>
        <p>
          <AdminMessage id={"Attribution: "} />
          {attribution || "—"}
        </p>
      </CardContent>
    </Card>
  )
}
