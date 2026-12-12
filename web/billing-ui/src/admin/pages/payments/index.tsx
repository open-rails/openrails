import { useAdminServices } from "#orba/context"
import { HugeiconsIcon } from "@hugeicons/react"
import {
  Cancel01Icon,
  Download01Icon,
  Search01Icon,
} from "@hugeicons/core-free-icons"
import * as React from "react"
import { useNavigate, useSearchParams } from "#orba/router"
import { useMutation, useQuery } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import type { Customer, Payment, PaymentAttempt } from "#orck/wire"

import { CursorPager } from "#orba/components/cursor-pager"
import { CustomerName } from "#orba/components/customer-name"
import { CustomerSearch } from "#orba/components/customer-search"
import { DataTable } from "#orba/components/data-table"
import { StatusBadge, statusLabel } from "#orba/components/status-badge"
import { Badge } from "#orba/components/ui/badge"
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
import {
  ATTEMPT_FILTERS,
  filtersFrom,
  type AttemptFilters,
  type PaymentFilters,
} from "#orba/lib/api/endpoints"
import { downloadCsv } from "#orba/lib/csv"
import { CHARGES, KINDS, kindLabel } from "./kinds"
import { useUrlCursor } from "#orba/lib/cursor-pages"
import {
  currencyScale,
  customerLabel,
  formatCard,
  formatDate,
  formatNativeAmount,
  parseAmount,
  railLabel,
} from "#orba/lib/format"

// Tabs: the charges by outcome, then the money that came back.
const TABS = [
  { value: "", label: "All" },
  { value: "succeeded", label: "Succeeded" },
  { value: "failed", label: "Failed" },
  { value: "refunded", label: "Refunded" },
  { value: "disputed", label: "Disputed" },
] as const
type Tab = (typeof TABS)[number]["value"]

const OUTCOMES: Partial<Record<Tab, string>> = {
  succeeded: "approved",
  failed: "declined,refused,error",
}

const ATTEMPT_ONLY_KEYS = ATTEMPT_FILTERS.filter(
  (k) => k !== "customer_id" && k !== "transaction_id"
)

// paymentsTabSource picks whether a Payments tab queries /v1/payments or
// /v1/payment-attempts. Settled tabs ("", "succeeded", "refunded", "disputed")
// read /v1/payments so imported settled charges without payment_attempts rows
// remain visible, searchable by transaction_id, and exportable; "failed" and
// Payment Health attempt deep-links read /v1/payment-attempts.
export function paymentsTabSource(
  tab: string,
  linked: AttemptFilters
): "attempts" | "payments" {
  if (tab === "failed") return "attempts"
  if (tab === "refunded" || tab === "disputed") return "payments"
  if (ATTEMPT_ONLY_KEYS.some((k) => Boolean(linked[k]))) return "attempts"
  return "payments"
}

// paymentStatus describes a Payment row's badge label and tone across charges,
// refunds, chargebacks, and dispute reversals.
export function paymentStatus(p: Pick<Payment, "kind" | "status">): {
  label: string
  tone: "settled" | "failed" | "refunded"
} {
  if (p.kind === "chargeback") return { label: "Disputed", tone: "failed" }
  if (p.kind === "refund") return { label: "Refunded", tone: "refunded" }
  if (p.kind === "dispute_reversal")
    return { label: "Dispute won", tone: "settled" }
  if (p.status === "refunded") return { label: "Refunded", tone: "refunded" }
  if (p.status === "partially_refunded")
    return { label: "Partially refunded", tone: "refunded" }
  return { label: "Succeeded", tone: "settled" }
}

// chargeStatus is an attempt's state in words: a failure and why, else its
// payment's (refunded or disputed), else succeeded.
function chargeStatus(
  a: PaymentAttempt,
  payment: Payment | undefined
): { label: string; tone: string; why?: string } {
  if (a.outcome === "refused")
    return { label: "Blocked", tone: "failed", why: a.reason }
  if (a.outcome !== "approved")
    return { label: "Failed", tone: "failed", why: a.reason }
  if (payment?.refunds.some((r) => r.kind === "chargeback"))
    return { label: "Disputed", tone: "failed" }
  if (payment?.status === "refunded")
    return { label: "Refunded", tone: "refunded" }
  if (payment?.status === "partially_refunded")
    return { label: "Partially refunded", tone: "refunded" }
  return { label: "Succeeded", tone: "settled" }
}

const toneClass: Record<string, string> = {
  settled: "bg-settled-surface text-settled",
  failed: "bg-failed-surface text-failed",
  refunded: "bg-refunded-surface text-refunded",
}

// formatPaymentDescription drops generic "Historical payment" placeholders and
// avoids duplicating the Kind column label (e.g. "Renewal" in both Description
// and Kind) when the table already renders a separate Kind column.
export function formatPaymentDescription(
  description: string | undefined | null,
  kind: string,
  { hasKindColumn = false }: { hasKindColumn?: boolean } = {}
): string {
  const cleaned = description?.trim() ?? ""
  const kindText = kindLabel(kind)
  const isGenericHistorical = cleaned.toLowerCase() === "historical payment"
  if (
    cleaned &&
    !isGenericHistorical &&
    (!hasKindColumn || cleaned.toLowerCase() !== kindText.toLowerCase())
  ) {
    return cleaned
  }
  return hasKindColumn ? "—" : kindText
}

// csvAmount exports an exact major-unit decimal; an amount that cannot be
// represented exactly aborts the export rather than writing a wrong figure.
function csvAmount(amount: string, currency: string): string {
  const scale = currencyScale(currency)
  const decimal = scale === undefined ? null : parseAmount(amount, scale)
  if (decimal === null)
    throw new Error(`${currency} amount ${amount} cannot be exported exactly`)
  return decimal
}

export function PaymentsPage() {
  const { toastApiError, adminMutations, adminQueries, invoiceQueries } =
    useAdminServices()

  const [params, setParams] = useSearchParams()
  const tab = (params.get("tab") ?? "") as Tab
  const customerChip = params.get("customer") ?? ""
  const paging = useUrlCursor()
  const navigate = useNavigate()
  const [search, setSearch] = React.useState(params.get("transaction_id") ?? "")
  const exportAttempts = useMutation(adminMutations.exportAttempts())
  const exportPayments = useMutation(adminMutations.exportPayments())

  // Settled tabs ("", "succeeded", "refunded", "disputed") read /v1/payments
  // so historical settled charges without payment_attempts rows are included;
  // "failed" and Payment Health attempt deep-links read /v1/payment-attempts.
  const linked = filtersFrom(params, ATTEMPT_FILTERS)
  const source = paymentsTabSource(tab, linked)
  const attemptFilters: AttemptFilters = {
    ...linked,
    kind: linked.kind ?? CHARGES,
    ...(OUTCOMES[tab] ? { outcome: OUTCOMES[tab] } : {}),
  }
  const paymentFilters: PaymentFilters = {
    customer_id: linked.customer_id,
    transaction_id: linked.transaction_id,
    ...(tab === "succeeded"
      ? { kind: "charge" as const }
      : tab === "refunded"
        ? { kind: "refund" as const, status: "succeeded" as const }
        : tab === "disputed"
          ? { kind: "chargeback" as const }
          : {}),
  }
  const returned = useQuery({
    ...adminQueries.payments(
      paymentFilters,
      paging.size,
      paging.cursor || undefined
    ),
    enabled: source === "payments",
  })
  // When searching by transaction_id on "All" and /v1/payments has no match,
  // fall back to /v1/payment-attempts so declined attempts remain findable too.
  const txFallbackAttempts =
    source === "payments" &&
    tab === "" &&
    Boolean(linked.transaction_id) &&
    returned.isSuccess &&
    (returned.data?.data.length ?? 0) === 0
  const attempts = useQuery({
    ...adminQueries.attempts(
      txFallbackAttempts
        ? {
            customer_id: linked.customer_id,
            transaction_id: linked.transaction_id,
          }
        : attemptFilters,
      paging.size,
      paging.cursor || undefined
    ),
    enabled: source === "attempts" || txFallbackAttempts,
  })
  const showingAttempts =
    source === "attempts" ||
    (txFallbackAttempts && (attempts.data?.data.length ?? 0) > 0)
  const disputeList = useQuery({
    ...adminQueries.disputes(
      { customer_id: linked.customer_id },
      Math.max(paging.size, 50)
    ),
    enabled: tab === "disputed",
  })
  const disputeByPayment = new Map(
    (disputeList.data?.data ?? []).flatMap((d) => {
      const entries: [string, typeof d][] = []
      if (d.reversal_payment_id) entries.push([d.reversal_payment_id, d])
      if (d.payment_id) entries.push([d.payment_id, d])
      return entries
    })
  )
  const rows = attempts.data?.data ?? []
  // Each succeeded charge's payment says whether it came back; each invoice
  // what it bought.
  const paymentIds = [
    ...new Set(rows.flatMap((a) => (a.payment_id ? [a.payment_id] : []))),
  ]
  const { data: paid } = useQuery({
    ...adminQueries.paymentsByIds(paymentIds),
    enabled: showingAttempts && paymentIds.length > 0,
  })
  const payments = new Map((paid?.data ?? []).map((p) => [p.id, p]))
  // A checkout's charge names its session: the invoice it paid is its
  // payment's.
  const invoiceOf = (r: {
    invoice_id: string | null
    payment_id?: string | null
  }) =>
    r.invoice_id ??
    (r.payment_id ? payments.get(r.payment_id)?.invoice_id : null) ??
    null
  const invoiceIds = [
    ...new Set(
      [...rows, ...(returned.data?.data ?? [])].flatMap((r) => {
        const id = invoiceOf(r)
        return id ? [id] : []
      })
    ),
  ]
  const { data: invoices } = useQuery(invoiceQueries.byIds(invoiceIds))
  const bought = new Map(
    (invoices?.data ?? []).map((o) => [o.id, o.lines[0]?.description])
  )
  const describe = (
    r: {
      invoice_id: string | null
      payment_id?: string | null
      kind: string
    },
    hasKindColumn: boolean
  ) => {
    const id = invoiceOf(r)
    return formatPaymentDescription(
      id ? bought.get(id) : undefined,
      r.kind,
      { hasKindColumn }
    )
  }

  const setFilters = (values: Record<string, string>) => {
    const p = new URLSearchParams(params)
    for (const [key, value] of Object.entries(values)) {
      if (value) p.set(key, value)
      else p.delete(key)
    }
    p.delete("cursor")
    setParams(p)
  }
  const pickCustomer = (c: Customer) =>
    setFilters({ customer_id: c.id, customer: customerLabel(c.contact) })

  const attemptColumns: ColumnDef<PaymentAttempt, unknown>[] = [
    {
      header: "Amount",
      cell: ({ row }) => (
        <span className="font-medium tabular-nums">
          {formatNativeAmount(row.original.amount, row.original.currency)}
        </span>
      ),
    },
    {
      header: "Status",
      cell: ({ row }) => {
        const payment = row.original.payment_id
          ? payments.get(row.original.payment_id)
          : undefined
        const s = chargeStatus(row.original, payment)
        return (
          <span
            className="flex flex-col items-start gap-0.5"
            data-status={s.label}
          >
            <Badge variant="secondary" className={toneClass[s.tone]}>
              {s.label}
            </Badge>
            {s.why && (
              <span className="text-xs text-muted-foreground">
                {statusLabel(s.why)}
              </span>
            )}
          </span>
        )
      },
    },
    {
      header: "Description",
      cell: ({ row }) => {
        const text = describe(row.original, true)
        return text === "—" ? (
          <span className="text-muted-foreground">—</span>
        ) : (
          text
        )
      },
    },
    {
      header: "Customer",
      cell: ({ row }) => (
        <CustomerName contact={row.original.customer_contact} />
      ),
    },
    {
      header: "Kind",
      cell: ({ row }) => kindLabel(row.original.kind),
    },
    {
      header: "Card",
      cell: ({ row }) => (
        <span className="text-muted-foreground">
          {formatCard(row.original.card)}
        </span>
      ),
    },
    {
      header: "Date",
      cell: ({ row }) => (
        <span className="text-muted-foreground tabular-nums">
          {formatDate(row.original.attempted_at)}
        </span>
      ),
    },
  ]

  const paymentColumns: ColumnDef<Payment, unknown>[] = [
    {
      header: "Amount",
      cell: ({ row }) => (
        <span className="font-medium tabular-nums">
          {formatNativeAmount(row.original.amount, row.original.currency)}
        </span>
      ),
    },
    {
      header: "Status",
      cell: ({ row }) => {
        const s = paymentStatus(row.original)
        const dispute =
          row.original.kind === "chargeback"
            ? (disputeByPayment.get(row.original.id) ??
              (row.original.refunded_payment_id
                ? disputeByPayment.get(row.original.refunded_payment_id)
                : undefined))
            : undefined
        return (
          <span
            className="inline-flex flex-wrap items-center gap-1.5"
            data-status={s.label}
          >
            <Badge variant="secondary" className={toneClass[s.tone]}>
              {s.label}
            </Badge>
            {dispute?.sync_status && dispute.sync_status !== "verified" && (
              <StatusBadge status={dispute.sync_status} />
            )}
          </span>
        )
      },
    },
    {
      header: "Description",
      cell: ({ row }) => describe(row.original, false),
    },
    {
      header: "Customer",
      cell: ({ row }) => (
        <CustomerName contact={row.original.customer_contact} />
      ),
    },
    {
      header: "Provider",
      cell: ({ row }) =>
        row.original.rail
          ? railLabel(row.original.rail)
          : statusLabel(row.original.channel),
    },
    {
      header: "Card",
      cell: ({ row }) => (
        <span className="text-muted-foreground">
          {formatCard(row.original.card)}
        </span>
      ),
    },
    {
      header: "Date",
      cell: ({ row }) => (
        <span className="text-muted-foreground tabular-nums">
          {formatDate(row.original.created_at)}
        </span>
      ),
    },
  ]

  const exportCsv = async () => {
    const day = new Date().toISOString().slice(0, 10)
    try {
      if (showingAttempts) {
        const out = await exportAttempts.mutateAsync(
          txFallbackAttempts
            ? {
                customer_id: linked.customer_id,
                transaction_id: linked.transaction_id,
              }
            : attemptFilters
        )
        downloadCsv(
          `payments-${tab || "all"}-${day}.csv`,
          [
            "attempt_id",
            "payment_id",
            "kind",
            "outcome",
            "reason",
            "amount",
            "currency",
            "rail",
            "card",
            "customer_id",
            "username",
            "email",
            "transaction_id",
            "attempted_at",
          ],
          out.map((a) => [
            a.id,
            a.payment_id,
            kindLabel(a.kind),
            a.outcome,
            a.reason,
            csvAmount(a.amount, a.currency),
            a.currency,
            a.rail,
            a.card?.last4 ? formatCard(a.card) : "",
            a.customer_id,
            a.customer_contact?.username,
            a.customer_contact?.email,
            a.transaction_id,
            a.attempted_at,
          ])
        )
        return
      }
      const out = await exportPayments.mutateAsync(paymentFilters)
      downloadCsv(
        `payments-${tab || "all"}-${day}.csv`,
        [
          "id",
          "kind",
          "status",
          "amount",
          "amount_refunded",
          "currency",
          "rail",
          "customer_id",
          "username",
          "email",
          "transaction_id",
          "created_at",
        ],
        out.map((r) => [
          r.id,
          r.kind,
          r.status,
          csvAmount(r.amount, r.currency),
          csvAmount(r.amount_refunded, r.currency),
          r.currency,
          r.rail,
          r.customer_id,
          r.customer_contact?.username,
          r.customer_contact?.email,
          r.transaction_id,
          r.created_at,
        ])
      )
    } catch (err) {
      toastApiError(err, "Export payments")
    }
  }

  const list = showingAttempts ? attempts : returned
  const kindItems = [
    { value: "all", label: "All kinds" },
    ...KINDS.map((k) => ({ value: k.value, label: k.label })),
  ]
  // Filters a health figure set that no control here shows.
  const shown = ["kind", "outcome", "customer_id", "transaction_id"]
  const linkedOnly = Object.keys(linked).filter((k) => !shown.includes(k))

  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h1 className="text-2xl font-semibold tracking-tight">Payments</h1>
        <div className="flex w-full flex-wrap items-center gap-3 sm:w-auto">
          <CustomerSearch onPick={pickCustomer} />
          <form
            className="relative"
            onSubmit={(e) => {
              e.preventDefault()
              setFilters({ transaction_id: search.trim() })
            }}
          >
            <HugeiconsIcon
              icon={Search01Icon}
              className="absolute top-1/2 left-2.5 size-4 -translate-y-1/2 text-muted-foreground"
            />
            <Input
              className="w-56 pl-8"
              placeholder="Transaction id"
              aria-label="Search by transaction id"
              value={search}
              onChange={(e) => setSearch(e.target.value)}
            />
          </form>
          <Button
            variant="outline"
            size="sm"
            onClick={exportCsv}
            disabled={
              exportAttempts.isPending ||
              exportPayments.isPending ||
              list.isPending ||
              !list.data?.data.length
            }
          >
            <HugeiconsIcon icon={Download01Icon} className="size-4" />
            {exportAttempts.isPending || exportPayments.isPending
              ? "Exporting…"
              : "Export CSV"}
          </Button>
        </div>
      </div>

      <Tabs
        value={tab}
        onValueChange={(v) => setFilters({ tab: v ?? "", outcome: "" })}
      >
        <TabsList
          variant="line"
          className="w-full justify-start gap-6 overflow-x-auto rounded-none p-0"
        >
          {TABS.map((t) => (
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

      <div className="flex flex-wrap items-center gap-3 text-sm">
        {source === "attempts" && (
          <Select
            items={kindItems}
            value={linked.kind ?? "all"}
            onValueChange={(v) =>
              setFilters({ kind: !v || v === "all" ? "" : v })
            }
          >
            <SelectTrigger className="w-40" aria-label="Kind">
              <SelectValue placeholder="Kind" />
            </SelectTrigger>
            <SelectContent>
              {kindItems.map((k) => (
                <SelectItem key={k.value} value={k.value}>
                  {k.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        )}
        {[
          ...(linked.customer_id
            ? [["customer_id", customerChip || "No contact", "customer"]]
            : []),
          ...(linked.transaction_id
            ? [["transaction_id", linked.transaction_id, ""]]
            : []),
          ...linkedOnly.map((k) => [k, linked[k as keyof AttemptFilters]!, ""]),
        ].map(([key, value, also]) => (
          <span
            key={key}
            className="inline-flex items-center gap-1 rounded-md bg-muted py-0.5 pr-1 pl-2"
          >
            <span className="text-muted-foreground">
              {statusLabel(key.replace(/_id$/, ""))}
            </span>
            <span className="font-medium">{value}</span>
            <Button
              variant="ghost"
              size="icon"
              className="size-5"
              aria-label={`Clear ${statusLabel(key)}`}
              onClick={() => {
                if (key === "transaction_id") setSearch("")
                setFilters({ [key]: "", ...(also ? { [also]: "" } : {}) })
              }}
            >
              <HugeiconsIcon icon={Cancel01Icon} className="size-3" />
            </Button>
          </span>
        ))}
      </div>

      {showingAttempts ? (
        <DataTable
          columns={attemptColumns}
          data={rows}
          loading={attempts.isPending}
          onRowClick={(a) =>
            navigate(
              a.payment_id
                ? `/payments/${a.payment_id}`
                : `/payments/attempts/${a.id}`
            )
          }
          emptyMessage={
            tab === "failed" ? "No failed payments." : "No payments match."
          }
          error={attempts.error}
          onRetry={() => void attempts.refetch()}
        />
      ) : (
        <DataTable
          columns={paymentColumns}
          data={returned.data?.data ?? []}
          loading={returned.isPending || (txFallbackAttempts && attempts.isPending)}
          onRowClick={(p) =>
            navigate(
              `/payments/${p.kind === "charge" ? p.id : (p.refunded_payment_id ?? p.id)}`
            )
          }
          emptyMessage={
            tab === "refunded"
              ? "No refunded payments."
              : tab === "disputed"
                ? "No disputes."
                : "No payments match."
          }
          error={returned.error}
          onRetry={() => void returned.refetch()}
        />
      )}
      <CursorPager
        pages={paging}
        rows={list.data?.data?.length ?? 0}
        nextCursor={list.data?.next_cursor}
        busy={list.isFetching}
      />
    </div>
  )
}
