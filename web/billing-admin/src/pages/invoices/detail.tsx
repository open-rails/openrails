import { AdminMessage, useAdminUI } from "#orba/ui-context"
import { useAdminServices } from "#orba/context"
import { useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Link, useParams } from "#orba/router"
import type { ColumnDef } from "@tanstack/react-table"

import { CursorPager } from "#orba/components/cursor-pager"
import { DataTable } from "#orba/components/data-table"
import {
  StatusBadge,
  statusLabel,
} from "#orba/components/status-badge"
import { MissingRecord } from "#orba/components/missing-record"
import { errorText } from "#orba/lib/error-text"
import { Button } from "#orba/components/ui/button"
import { Input } from "#orba/components/ui/input"
import { Label } from "#orba/components/ui/label"
import {
  Card,
  CardContent,
  CardHeader,
  CardTitle,
} from "#orba/components/ui/card"
import {
  Dialog,
  DialogContent,
  DialogHeader,
  DialogTitle,
  DialogDescription,
  DialogFooter,
} from "#orba/components/ui/dialog"
import { useCursorPages } from "#orba/lib/cursor-pages"
import type {
  Invoice,
  InvoiceUsage,
  Payment,
} from "@openrails/billing-ui/wire"
import type { UsageAction } from "#orba/lib/api/invoice-endpoints"

import { useAdminUpdates } from "#orba/lib/capabilities"
import {
  currencyScale,
  formatDate,
  formatNativeAmount,
  formatScaledAmount,
  railLabel,
} from "#orba/lib/format"
import { taxDisplay } from "../customers/invoice-profile-model"
import {
  usageActionDescriptions,
  usageActionLabels,
  usageActions,
  usagePaymentAmount,
  usageResultMessage,
} from "./model"
import {
  IssueCreditNoteDialog,
  creditNoteReasonLabel,
  useMerchantUnitScales,
} from "./issue-credit-note-dialog"

const historyColumns: ColumnDef<Payment, unknown>[] = [
  {
    header: "Paid",
    cell: ({ row }) => formatDate(row.original.created_at),
  },
  {
    header: "Amount",
    cell: ({ row }) =>
      formatNativeAmount(row.original.amount, row.original.currency),
  },
  {
    header: "Status",
    cell: ({ row }) => <StatusBadge status={row.original.status} />,
  },
  {
    header: "Method",
    cell: ({ row }) =>
      row.original.rail
        ? railLabel(row.original.rail)
        : statusLabel(row.original.channel),
  },
  {
    header: "Reference",
    cell: ({ row }) => row.original.transaction_id || "—",
  },
]
export function InvoiceDetailPage() {
  const { invoiceQueries } = useAdminServices()

  const { id = "" } = useParams()
  const { data: invoice, isPending, error } = useQuery(invoiceQueries.detail(id))
  if (isPending)
    return (
      <p>
        <AdminMessage id={"Loading invoice…"} />
      </p>
    )
  if (!invoice)
    return (
      <MissingRecord
        title="Invoice not found"
        error={error}
        back="/invoices"
        backLabel="Invoices"
      />
    )
  return <InvoiceDetail key={invoice.id} invoice={invoice} />
}
const FINALIZED_CREDITABLE_STATUSES = new Set([
  "open",
  "paid",
  "uncollectible",
])

export function InvoiceDetail({ invoice }: { invoice: Invoice }) {
  const { invoiceQueries, adminQueries } = useAdminServices()
  const { text } = useAdminUI()
  const canUpdate = useAdminUpdates()
  const unitScales = useMerchantUnitScales()
  const [creditNoteOpen, setCreditNoteOpen] = useState(false)

  const paging = useCursorPages(invoice.id, 25)
  const history = useQuery(
    invoiceQueries.payments(invoice.id, paging.size, paging.cursor)
  )
  const creditNotes = useQuery(
    adminQueries.creditNotes({ invoice_id: invoice.id }, 25)
  )
  const canIssueCreditNote =
    canUpdate && FINALIZED_CREDITABLE_STATUSES.has(invoice.status)
  const failure = invoice.payment.last_payment_error
  return (
    <div className="flex flex-col gap-5">
      <Link to="/invoices" className="text-sm underline">
        <AdminMessage id={"← Invoices"} />
      </Link>
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex flex-wrap items-center gap-3">
          <h1 className="text-2xl font-semibold tracking-tight">
            {invoice.number != null ? `#${invoice.number}` : invoice.id}
          </h1>
          <StatusBadge status={invoice.status} />
          {invoice.usage?.delinquent && <StatusBadge status="delinquent" />}
        </div>
        {canIssueCreditNote && (
          <Button
            type="button"
            variant="outline"
            onClick={() => setCreditNoteOpen(true)}
          >
            <AdminMessage id="Issue credit note" />
          </Button>
        )}
      </div>
      <p className="text-sm">
        <AdminMessage id={"Customer"} />{" "}
        <Link className="underline" to={`/customers/${invoice.customer_id}`}>
          {invoice.customer_id}
        </Link>{" "}
        · {invoice.origin} · {invoice.currency}
      </p>
      {invoice.checkout_session_id && (
        <Link to={`/checkout-sessions/${invoice.checkout_session_id}`} className="text-sm underline">
          <AdminMessage id="View checkout session" />
        </Link>
      )}
      <div className="grid gap-4 grid-cols-[repeat(auto-fill,minmax(min(100%,max(10rem,calc((100%_-_2rem)/3))),1fr))]">
        {[
          ["Total", invoice.total],
          ...(invoice.usage
            ? [
                ["Paid", invoice.usage.amount_paid],
                ["Unpaid", invoice.usage.amount_due],
              ]
            : []),
        ].map(([label, value]) => (
          <Card key={String(label)}>
            <CardHeader>
              <CardTitle>{label}</CardTitle>
            </CardHeader>
            <CardContent className="text-xl">
              {formatNativeAmount(value, invoice.currency)}
            </CardContent>
          </Card>
        ))}
      </div>
      {invoice.usage && (
        <UsageFacts usage={invoice.usage} method={invoice.collection_method} />
      )}
      {invoice.renewal && (
        <Card>
          <CardHeader>
            <CardTitle>
              <AdminMessage id={"Renewal"} />
            </CardTitle>
          </CardHeader>
          <CardContent className="grid gap-3 text-sm @min-[40rem]/page:grid-cols-2">
            <p>
              <AdminMessage id={"Subscription:"} />{" "}
              <Link
                className="underline"
                to={`/subscriptions/${invoice.renewal.subscription_id}`}
              >
                <AdminMessage id={"Open its subscription"} />
              </Link>
            </p>
            <p>
              <AdminMessage id={"Period: "} />
              {formatDate(invoice.renewal.period_starts_at)} –{" "}
              {formatDate(invoice.renewal.period_ends_at)}
            </p>
            <p>
              <AdminMessage id={"Due: "} />
              {formatDate(invoice.renewal.due_at)}
            </p>
          </CardContent>
        </Card>
      )}
      <Card>
        <CardHeader>
          <CardTitle>
            <AdminMessage id={"Lines"} />
          </CardTitle>
        </CardHeader>
        <CardContent>
          <table className="w-full text-sm">
            <thead>
              <tr className="text-left">
                <th>
                  <AdminMessage id={"Description"} />
                </th>
                <th>
                  <AdminMessage id={"Quantity"} />
                </th>
                <th className="text-right">
                  <AdminMessage id={"Amount"} />
                </th>
              </tr>
            </thead>
            <tbody>
              {invoice.lines.map((line) => (
                <tr key={line.id}>
                  <td className="py-2">
                    {line.description}
                    {line.source && (
                      <p className="text-xs text-muted-foreground">
                        {line.source}
                      </p>
                    )}
                  </td>
                  <td>{line.quantity ?? "—"}</td>
                  <td className="text-right">
                    {formatNativeAmount(line.amount, invoice.currency)}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
          {!invoice.lines.length && (
            <p>
              <AdminMessage id={"No lines."} />
            </p>
          )}
        </CardContent>
      </Card>
      <Card>
        <CardHeader>
          <CardTitle>
            <AdminMessage id={"Payment"} />
          </CardTitle>
        </CardHeader>
        <CardContent className="space-y-3 text-sm">
          <p>
            <AdminMessage id={"Status: "} />
            <StatusBadge status={invoice.payment.status} />
          </p>
          {invoice.collection_owner !== "engine" && (
            <p>
              {invoice.collection_owner === "nmi_schedule"
                ? "Collection follows the NMI schedule. Recovery is coordinated through the subscription."
                : "The payment provider collects this bill. Payment activity appears in the history below."}
            </p>
          )}
          {invoice.source && (
            <p>
              {invoice.source.kind} · {invoice.source.key}
            </p>
          )}
          {failure && (
            <p>
              <AdminMessage id={"Last failure: "} />
              {failure.message}
            </p>
          )}
          {invoice.usage && <UsageActions invoice={invoice} />}
          {!invoice.usage && invoice.payment.status === "processing" && (
            <p role="status">
              <AdminMessage
                id={
                  "The payment provider hasn't confirmed this invoice's payment yet. It settles once the provider shows the result."
                }
              />
            </p>
          )}
        </CardContent>
      </Card>
      <Card>
        <CardHeader>
          <CardTitle>
            <AdminMessage id={"Payment history"} />
          </CardTitle>
        </CardHeader>
        <CardContent>
          {history.error ? (
            <p role="alert" className="text-destructive">
              {errorText(history.error).text}
            </p>
          ) : (
            <>
              <DataTable
                columns={historyColumns}
                data={history.data?.data ?? []}
                loading={history.isPending}
                emptyMessage="No payments recorded."
              />
              <CursorPager
                pages={paging}
                rows={history.data?.data?.length ?? 0}
                nextCursor={history.data?.next_cursor}
                busy={history.isFetching}
              />
            </>
          )}
        </CardContent>
      </Card>
      <Card>
        <CardHeader className="flex flex-row flex-wrap items-center justify-between gap-2">
          <CardTitle>
            <AdminMessage id="Credit notes" />
          </CardTitle>
          <Link
            className="text-xs underline"
            to={`/invoices/credit-notes?invoice_id=${encodeURIComponent(invoice.id)}`}
          >
            <AdminMessage id="View in credit notes" />
          </Link>
        </CardHeader>
        <CardContent>
          {creditNotes.error ? (
            <p role="alert" className="text-sm text-destructive">
              {errorText(creditNotes.error).text}
            </p>
          ) : creditNotes.isPending ? (
            <p className="text-sm text-muted-foreground">
              <AdminMessage id="Loading…" />
            </p>
          ) : !creditNotes.data?.data.length ? (
            <p className="text-sm text-muted-foreground">
              <AdminMessage id="No credit notes issued for this invoice." />
            </p>
          ) : (
            <table className="w-full text-sm">
              <thead>
                <tr className="text-left text-xs text-muted-foreground">
                  <th className="pb-2">
                    <AdminMessage id="Number" />
                  </th>
                  <th className="pb-2">
                    <AdminMessage id="Reason" />
                  </th>
                  <th className="pb-2">
                    <AdminMessage id="Issued" />
                  </th>
                  <th className="pb-2 text-right">
                    <AdminMessage id="Total" />
                  </th>
                </tr>
              </thead>
              <tbody>
                {creditNotes.data.data.map((cn) => (
                  <tr key={cn.id} className="border-t">
                    <td className="py-2 font-mono text-xs font-medium">
                      <Link
                        className="underline"
                        to={`/invoices/credit-notes?invoice_id=${encodeURIComponent(invoice.id)}`}
                      >
                        {cn.number}
                      </Link>
                    </td>
                    <td className="py-2">
                      {text(creditNoteReasonLabel(cn.reason))}
                    </td>
                    <td className="py-2">{formatDate(cn.issued_at)}</td>
                    <td className="py-2 text-right tabular-nums">
                      {formatScaledAmount(cn.total, cn.currency, unitScales)}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </CardContent>
      </Card>
      {canIssueCreditNote && (
        <IssueCreditNoteDialog
          open={creditNoteOpen}
          onOpenChange={setCreditNoteOpen}
          invoice={invoice}
        />
      )}
    </div>
  )
}

function UsageFacts({
  usage,
  method,
}: {
  usage: InvoiceUsage
  method: string
}) {
  return (
    <Card>
      <CardHeader>
        <CardTitle>
          <AdminMessage id={"Usage billed"} />
        </CardTitle>
      </CardHeader>
      <CardContent className="grid gap-3 text-sm @min-[40rem]/page:grid-cols-2">
        <p>
          <AdminMessage id={"Period: "} />
          {formatDate(usage.period_starts_at)} –{" "}
          {formatDate(usage.period_ends_at)}
        </p>
        <p>
          <AdminMessage id={"Due: "} />
          {formatDate(usage.due_at)}
        </p>
        <p>
          <AdminMessage id={"Collection:"} />{" "}
          {method === "send_invoice"
            ? "Manual remittance"
            : "Saved payment method"}
        </p>
        <p>
          <AdminMessage id={"Next attempt: "} />
          {formatDate(usage.next_collection_attempt_at)}
        </p>
        <p>
          <AdminMessage id={"Purchase order: "} />
          {usage.po_number ?? "—"}
        </p>
        <p>
          <AdminMessage id={"Memo: "} />
          {usage.memo ?? "—"}
        </p>
        <div>
          <p className="font-medium">
            <AdminMessage id={"Billing contacts"} />
          </p>
          {usage.billing_contacts.length ? (
            usage.billing_contacts.map((c, i) => (
              <p key={i}>
                {c.name ? `${c.name} · ` : ""}
                {c.email}
              </p>
            ))
          ) : (
            <p>—</p>
          )}
        </div>
        <div>
          <p className="font-medium">
            <AdminMessage id={"Tax details"} />
          </p>
          {Object.entries(usage.tax ?? {}).map(([key, value]) => (
            <p key={key}>
              {key}: {taxDisplay(value)}
            </p>
          ))}
        </div>
        <p className="text-muted-foreground @min-[40rem]/page:col-span-2">
          <AdminMessage
            id={
              "These are the customer's invoice profile when the invoice was billed. Editing the profile affects later invoices."
            }
          />
        </p>
      </CardContent>
    </Card>
  )
}

function UsageActions({ invoice }: { invoice: Invoice }) {
  const { toast, usageActionMutation } = useAdminServices()

  const { id: adminId } = useAdminUI()

  const canUpdate = useAdminUpdates()
  const [action, setAction] = useState<UsageAction | null>(null)
  const [amount, setAmount] = useState("")
  const [reference, setReference] = useState("")
  const [error, setError] = useState<string | null>(null)
  const client = useQueryClient()
  const mutation = useMutation(usageActionMutation(client, invoice.customer_id))
  const actions = canUpdate ? usageActions(invoice) : []
  async function submit() {
    if (!action || mutation.isPending) return
    setError(null)
    try {
      if (!actions.includes(action))
        throw new Error(
          "This action is no longer available. Refresh the invoice before continuing."
        )
      if (action === "record_payment" && !reference.trim())
        throw new Error("Enter the bank or payment reference.")
      let paid: string | undefined
      if (action === "record_payment") {
        const scale = currencyScale(invoice.currency)
        if (scale === undefined)
          throw new Error(`${invoice.currency} is not a registered currency.`)
        paid = usagePaymentAmount(amount, invoice.usage!.amount_due, scale)
      }
      const result = await mutation.mutateAsync({
        id: invoice.id,
        action,
        amount: paid,
        reference: reference.trim(),
      })
      toast(usageResultMessage(result))
      setAction(null)
    } catch (failure) {
      setError(
        failure instanceof Error ? failure.message : "Invoice action failed."
      )
    }
  }
  return (
    <>
      {invoice.payment.status === "processing" && (
        <p role="status">
          <AdminMessage
            id={
              "A collection of this invoice is in progress. Other actions wait until its provider answers."
            }
          />
        </p>
      )}
      <div className="flex flex-wrap gap-2">
        {actions.map((value) => (
          <Button
            key={value}
            variant={value === "waive_balance" ? "destructive" : "outline"}
            onClick={() => {
              setAction(value)
              setError(null)
            }}
          >
            {usageActionLabels[value]}
          </Button>
        ))}
      </div>
      {!actions.length && invoice.payment.status !== "processing" && (
        <p className="text-muted-foreground">
          <AdminMessage
            id={
              "No actions are available for your permissions and this invoice's state."
            }
          />
        </p>
      )}
      <Dialog
        open={action !== null}
        onOpenChange={(open) => {
          if (!open && !mutation.isPending) setAction(null)
        }}
      >
        <DialogContent>
          <DialogHeader>
            <DialogTitle>
              {action ? usageActionLabels[action] : "Invoice action"}
            </DialogTitle>
            <DialogDescription>
              {action ? usageActionDescriptions[action] : ""}
            </DialogDescription>
          </DialogHeader>
          {action === "record_payment" && (
            <div className="space-y-3">
              <div>
                <Label htmlFor={adminId("invoice-payment-amount")}>
                  <AdminMessage id={"Amount ("} />
                  {invoice.currency})
                </Label>
                <Input
                  id={adminId("invoice-payment-amount")}
                  inputMode="decimal"
                  value={amount}
                  onChange={(e) => setAmount(e.target.value)}
                />
              </div>
              <div>
                <Label htmlFor={adminId("invoice-payment-reference")}>
                  <AdminMessage id={"Payment reference"} />
                </Label>
                <Input
                  id={adminId("invoice-payment-reference")}
                  maxLength={255}
                  value={reference}
                  onChange={(e) => setReference(e.target.value)}
                />
              </div>
            </div>
          )}
          {error && (
            <p role="alert" className="text-destructive">
              {error}
            </p>
          )}
          <DialogFooter>
            <Button
              variant="outline"
              disabled={mutation.isPending}
              onClick={() => setAction(null)}
            >
              <AdminMessage id={"Cancel"} />
            </Button>
            <Button
              disabled={
                mutation.isPending || !action || !actions.includes(action)
              }
              onClick={() => void submit()}
            >
              {mutation.isPending ? "Working…" : "Confirm"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </>
  )
}
