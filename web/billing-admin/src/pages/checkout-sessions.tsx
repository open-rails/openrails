import { HugeiconsIcon } from "@hugeicons/react"
import { ArrowLeft01Icon, Cancel01Icon } from "@hugeicons/core-free-icons"
import { useQuery } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"

import { CursorPager } from "#orba/components/cursor-pager"
import { CustomerName } from "#orba/components/customer-name"
import { CustomerSearch } from "#orba/components/customer-search"
import { DataTable } from "#orba/components/data-table"
import { Fact } from "#orba/components/fact-card"
import { MissingRecord } from "#orba/components/missing-record"
import { StatusBadge, statusLabel } from "#orba/components/status-badge"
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
import { useAdminServices } from "#orba/context"
import { useUrlCursor } from "#orba/lib/cursor-pages"
import { errorText } from "#orba/lib/error-text"
import {
  customerLabel,
  formatDate,
  formatNativeAmount,
} from "#orba/lib/format"
import { FACT_TILES } from "#orba/lib/tile-grids"
import { Link, useNavigate, useParams, useSearchParams } from "#orba/router"
import { AdminMessage, useAdminUI } from "#orba/ui-context"
import type { CheckoutFacts, CheckoutSession } from "@openrails/billing-ui/wire"

const STATUS_VALUES = ["open", "complete", "expired"] as const
const ORIGIN_VALUES = [
  { value: "customer", label: "Customer" },
  { value: "merchant", label: "Merchant" },
] as const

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
  const customerId = params.get("customer_id") || undefined
  const customerChip = params.get("customer") ?? ""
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

  const statusItems = [
    { value: "all", label: text("All statuses") },
    ...STATUS_VALUES.map((state) => ({
      value: state,
      label: text(statusLabel(state)),
    })),
  ]
  const originItems = [
    { value: "all", label: text("All origins") },
    ...ORIGIN_VALUES.map((item) => ({
      value: item.value,
      label: text(item.label),
    })),
  ]

  return (
    <div className="flex flex-col gap-5">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h1 className="text-2xl font-semibold tracking-tight">
          <AdminMessage id="Checkout sessions" />
        </h1>
        <CustomerSearch
          onPick={(picked) => {
            const next = new URLSearchParams(params)
            next.set("customer_id", picked.id)
            const label = customerLabel(picked.contact)
            if (label) next.set("customer", label)
            else next.delete("customer")
            next.delete("cursor")
            setParams(next)
          }}
        />
      </div>
      <div className="flex flex-wrap items-center gap-3 text-sm">
        <Select
          items={statusItems}
          value={status || "all"}
          onValueChange={(value) =>
            setFilter("status", !value || value === "all" ? "" : value)
          }
        >
          <SelectTrigger className="w-40" aria-label={text("Status")}>
            <SelectValue placeholder={text("All statuses")} />
          </SelectTrigger>
          <SelectContent>
            {statusItems.map((item) => (
              <SelectItem key={item.value} value={item.value}>
                {item.label}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        <Select
          items={originItems}
          value={origin || "all"}
          onValueChange={(value) =>
            setFilter("origin", !value || value === "all" ? "" : value)
          }
        >
          <SelectTrigger className="w-40" aria-label={text("Origin")}>
            <SelectValue placeholder={text("All origins")} />
          </SelectTrigger>
          <SelectContent>
            {originItems.map((item) => (
              <SelectItem key={item.value} value={item.value}>
                {item.label}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        {customerId && (
          <span
            data-testid="active-customer-filter"
            className="inline-flex items-center gap-1 rounded-md bg-muted py-0.5 pr-1 pl-2"
          >
            <span className="text-muted-foreground">
              <AdminMessage id="Customer" />
            </span>
            <span className="font-medium">{customerChip || customerId}</span>
            <Button
              type="button"
              variant="ghost"
              size="icon"
              className="size-5"
              aria-label={text("Clear customer filter")}
              onClick={() => {
                const next = new URLSearchParams(params)
                next.delete("customer_id")
                next.delete("customer")
                next.delete("cursor")
                setParams(next)
              }}
            >
              <HugeiconsIcon icon={Cancel01Icon} className="size-3" />
            </Button>
          </span>
        )}
      </div>
      {sessions.error ? (
        <div
          role="alert"
          className="flex flex-wrap items-center gap-3 text-sm text-destructive"
        >
          <span>{errorText(sessions.error).text}</span>
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={sessions.isFetching}
            onClick={() => void sessions.refetch()}
          >
            <AdminMessage id="Retry" />
          </Button>
        </div>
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
  const navigate = useNavigate()
  const { data: session, isPending, error } = useQuery(invoiceQueries.checkoutSession(id))
  if (isPending)
    return (
      <p className="text-sm text-muted-foreground">
        <AdminMessage id="Loading checkout…" />
      </p>
    )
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
  const link = "text-xs underline-offset-2 hover:underline"
  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-center gap-3">
        <Button
          type="button"
          variant="ghost"
          size="icon"
          onClick={() => navigate(-1)}
          aria-label={text("Back")}
        >
          <HugeiconsIcon icon={ArrowLeft01Icon} className="size-4" />
        </Button>
        <div className="min-w-0">
          <h1 className="flex flex-wrap items-center gap-2 text-2xl font-semibold tracking-tight">
            {session.lines[0]?.description || text("Checkout session")}
            <StatusBadge status={session.status} />
          </h1>
          <p className="text-sm text-muted-foreground">
            {customer(session)} · {statusLabel(session.origin)}
          </p>
          <p className="font-mono text-xs [overflow-wrap:anywhere] text-muted-foreground">
            {session.id}
          </p>
        </div>
        {session.invoice_id && (
          <div className="sm:ml-auto">
            <Link
              to={`/invoices/${session.invoice_id}`}
              className="text-sm underline underline-offset-2"
            >
              <AdminMessage id="View paid invoice" />
            </Link>
          </div>
        )}
      </div>

      <div className={FACT_TILES}>
        <Fact label={text("Total")}>
          {formatNativeAmount(session.total, session.currency)}
        </Fact>
        <Fact label={text("Customer")}>
          <Link className={link} to={`/customers/${session.customer_id}`}>
            <CustomerName contact={session.customer_contact} />
          </Link>
        </Fact>
        <Fact label={text("Origin")}>{text(statusLabel(session.origin))}</Fact>
        {dates.flatMap(([label, value]) =>
          value
            ? [
                <Fact key={label} label={text(label)}>
                  {formatDate(value)}
                </Fact>,
              ]
            : []
        )}
      </div>

      {session.payment.last_payment_error && (
        <div
          role="alert"
          className="rounded-md border border-destructive/40 bg-destructive/5 p-3 text-sm text-destructive"
        >
          {session.payment.last_payment_error.message}
        </div>
      )}

      <Card>
        <CardHeader>
          <CardTitle className="text-sm">
            <AdminMessage id="Line items" />
          </CardTitle>
        </CardHeader>
        <CardContent className="text-sm">
          {session.lines.map((line, index) => (
            <div
              className="flex items-center justify-between gap-4 py-2"
              key={index}
            >
              <span>
                {line.description}
                {line.quantity && line.quantity > 1 ? ` × ${line.quantity}` : ""}
              </span>
              <span>{formatNativeAmount(line.amount, session.currency)}</span>
            </div>
          ))}
          <div className="flex items-center justify-between border-t pt-3 font-semibold">
            <AdminMessage id="Total" />
            <span>{formatNativeAmount(session.total, session.currency)}</span>
          </div>
        </CardContent>
      </Card>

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
        <CardTitle className="text-sm">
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
