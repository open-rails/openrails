import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { useAdminServices } from "#orck/admin/context"
import { HugeiconsIcon } from "@hugeicons/react"
import { Cancel01Icon } from "@hugeicons/core-free-icons"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Link } from "#orck/admin/router"

import { CursorPager } from "#orck/admin/components/cursor-pager"
import { CustomerName } from "#orck/admin/components/customer-name"
import { Badge } from "#orck/admin/components/ui/badge"
import { Button } from "#orck/admin/components/ui/button"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orck/admin/components/ui/table"
import { useAdminUpdates } from "#orck/admin/lib/capabilities"
import { useConfirm } from "#orck/admin/lib/confirm"
import { useCursorPages } from "#orck/admin/lib/cursor-pages"
import { formatDay, formatNativeAmount, shortId } from "#orck/admin/lib/format"
import type {
  Incident,
  IncidentActionDone,
  IncidentItem,
  MerchantControls,
} from "#orck/client/generated/wire"

// duplicateSubscriptions reports a billing.duplicate incident about
// subscriptions: its items are decided one by one.
export const duplicateSubscriptions = (incident: Incident) =>
  incident.type === "billing.duplicate" && incident.subject === "subscription"

// DuplicateLeg is one subscription of a duplicate pair as its item states
// it.
interface DuplicateLeg {
  subscription_id: string
  customer_id: string
  started_at: string
  last_charge_at: string | null
  amount: string | null
  currency: string | null
}

// Duplicate is an item of a duplicate-subscriptions incident: one account
// billed by a later subscription (duplicate) beside the one kept.
interface Duplicate {
  match: "customer" | "email"
  product_key: string
  duplicate: DuplicateLeg
  kept: DuplicateLeg
  charge_count: number
  refundable_count: number
  refundable_totals: Record<string, string>
}

// duplicateOf reads an item's body, null when it is not one.
function duplicateOf(item: IncidentItem): Duplicate | null {
  const body = item.body as Record<string, unknown> | null
  const local = (body?.local ?? body) as Partial<Duplicate> | undefined
  if (!local?.duplicate?.subscription_id || !local.kept?.subscription_id)
    return null
  return {
    match: local.match === "email" ? "email" : "customer",
    product_key: local.product_key ?? "",
    duplicate: local.duplicate,
    kept: local.kept,
    charge_count: local.charge_count ?? 0,
    refundable_count: local.refundable_count ?? 0,
    refundable_totals: local.refundable_totals ?? {},
  }
}

// totalText spells per-currency totals: "$20.00" or "$20.00 + €5.00".
function totalText(totals: Record<string, string>): string {
  const parts = Object.entries(totals).map(([currency, amount]) =>
    formatNativeAmount(amount, currency)
  )
  return parts.length ? parts.join(" + ") : "—"
}

// outcomeText says what an approval did: the cancel, and each refund
// completed, queued (held while writes are) or refused by its provider.
function outcomeText(execution: IncidentActionDone["execution"]) {
  const refunds = Array.isArray(execution?.refunds)
    ? (execution.refunds as { refund?: string; error?: string }[])
    : []
  const count = (state: string) =>
    refunds.filter((r) => r.refund === state).length
  const parts = [
    execution?.cancel === "noop_already_canceled"
      ? "Duplicate already canceled"
      : "Duplicate canceled",
  ]
  if (count("completed")) parts.push(`${count("completed")} refunded`)
  if (count("queued")) parts.push(`${count("queued")} refunds queued`)
  const refused = refunds.filter((r) => r.refund === "refused")
  if (refused.length) parts.push(`${refused.length} refunds refused`)
  return {
    title: parts.join("; "),
    refused: refused.map((r) => r.error ?? "refused").join("; "),
  }
}

// writesNote is what the merchant's controls hold of the approval's provider
// writes: while read-only the refunds and the provider cancel wait.
function writesNote(controls?: MerchantControls): string {
  if (controls?.writes === "readonly")
    return "This merchant is read-only: the approval is recorded and the subscription is canceled in OpenRails, but its refunds and its cancel at the provider are held until writes are turned on."
  if (controls && !controls.destructive_armed)
    return "Destructive actions are off: the refunds run, and the cancel at the provider waits until they are armed. While a merchant is read-only, the refunds and the provider cancel are held."
  return "While a merchant is read-only, the refunds and the cancel at the provider are held until writes are turned on."
}

// DuplicateRecords pages a duplicate incident's open items, each with its
// two actions: cancel the duplicate and refund it (cancel_and_refund), or
// dismiss the item. canUpdate (merchant configuration's manage) dismisses;
// approving cancels and refunds, which also need customer support's manage.
// An approved item is decided: it stays open only until its refunds and
// provider cancel have run, and is counted, not offered again.
export function DuplicateRecords({
  incident,
  canUpdate,
}: {
  incident: Incident
  canUpdate: boolean
}) {
  const { adminQueries } = useAdminServices()
  const customerWrites = useAdminUpdates()
  const canApprove = canUpdate && customerWrites
  const pages = useCursorPages(incident.id, 25)
  const { data, isPending, isFetching } = useQuery(
    adminQueries.incidentItems(incident.id, {
      limit: pages.size,
      cursor: pages.cursor,
    })
  )
  const { data: controls } = useQuery({
    ...adminQueries.merchantControls(),
    enabled: canApprove,
  })
  const items = data?.data ?? []
  const rows = items.filter((item) => !item.action)
  const approved = items.length - rows.length
  if (isPending)
    return (
      <p className="text-sm text-muted-foreground">
        <AdminMessage id={"Loading…"} />
      </p>
    )
  return (
    <div className="flex flex-col gap-3" data-testid="duplicate-records">
      <p className="text-xs font-medium text-muted-foreground uppercase">
        <AdminMessage id={"Duplicate subscriptions"} />
      </p>
      {!rows.length ? (
        <p className="text-sm text-muted-foreground">
          <AdminMessage id={"No open records."} />
        </p>
      ) : (
        rows.map((item) => {
          const duplicate = duplicateOf(item)
          return duplicate ? (
            <DuplicateRecord
              key={item.key}
              incident={incident}
              item={item}
              duplicate={duplicate}
              canDismiss={canUpdate}
              canApprove={canApprove}
              controls={controls}
            />
          ) : (
            <p key={item.key} className="text-xs">
              {item.key}
            </p>
          )
        })
      )}
      {approved > 0 && (
        <p
          className="text-xs text-muted-foreground"
          data-testid="duplicate-approved"
        >
          {approved}{" "}
          <AdminMessage
            id={
              "approved: each clears once its refunds and provider cancel have run."
            }
          />
        </p>
      )}
      <CursorPager
        pages={pages}
        rows={items.length}
        nextCursor={data?.next_cursor}
        busy={isFetching}
      />
    </div>
  )
}

function DuplicateRecord({
  incident,
  item,
  duplicate: d,
  canDismiss,
  canApprove,
  controls,
}: {
  incident: Incident
  item: IncidentItem
  duplicate: Duplicate
  canDismiss: boolean
  canApprove: boolean
  controls?: MerchantControls
}) {
  const { text } = useAdminUI()
  const { adminMutations, toast, toastApiError } = useAdminServices()
  const queryClient = useQueryClient()
  const confirm = useConfirm()
  const acting = useMutation(adminMutations.actOnIncident(queryClient))
  const dismissal = useMutation(adminMutations.dismissIncident(queryClient))
  const busy = acting.isPending || dismissal.isPending
  const refundTotal = totalText(d.refundable_totals)
  const unrefundable = d.charge_count - d.refundable_count

  const cancelAndRefund = async () => {
    const ok = await confirm({
      title: text("Cancel the duplicate and refund it?"),
      description: (
        <span className="grid gap-2">
          <span>
            {text("Cancels ")}
            <span className="font-mono">
              {shortId(d.duplicate.subscription_id, 12)}
            </span>
            {text(" now, at its provider and in OpenRails, and refunds ")}
            {d.refundable_count}
            {text(" charges since the kept subscription began")} ({refundTotal}
            ). {text("Access continues through the kept subscription.")}
          </span>
          {unrefundable > 0 && (
            <span>
              {unrefundable}{" "}
              {text(
                "charges cannot be refunded here: already returned, or on a provider OpenRails does not refund."
              )}
            </span>
          )}
          <span data-testid="duplicate-writes-note" className="font-medium">
            {text(writesNote(controls))}
          </span>
        </span>
      ),
      confirmLabel: text("Cancel duplicate and refund"),
      cancelLabel: text("Keep both"),
      tone: "destructive",
    })
    if (!ok) return
    try {
      const result = await acting.mutateAsync({
        id: incident.id,
        action: "cancel_and_refund",
        items: [item.key],
        reason: "billed twice",
      })
      const outcome = outcomeText(result.done[0]?.execution ?? null)
      if (outcome.refused)
        toast.warning(text(outcome.title), { description: outcome.refused })
      else toast.success(text(outcome.title))
    } catch (err) {
      toastApiError(err, text("Cancel duplicate and refund"))
    }
  }

  // The X says the item is no duplicate.
  const dismiss = async () => {
    try {
      await dismissal.mutateAsync({
        id: incident.id,
        item: item.key,
        reason: "Not a duplicate",
      })
      toast.success(text("Record dismissed"))
    } catch (err) {
      toastApiError(err, text("Dismiss"))
    }
  }

  const customers = [...new Set([d.duplicate.customer_id, d.kept.customer_id])]
  return (
    <div className="grid gap-2 rounded-md border p-3" data-duplicate={item.key}>
      <div className="flex flex-wrap items-start justify-between gap-2">
        <div className="flex min-w-0 flex-wrap items-center gap-2 text-sm">
          {customers.map((id) => (
            <DuplicateCustomer key={id} id={id} />
          ))}
          <Badge variant="secondary" data-match={d.match}>
            {text(d.match === "email" ? "Same email" : "Same customer")}
          </Badge>
          {d.product_key && (
            <span className="text-xs text-muted-foreground">
              {d.product_key}
            </span>
          )}
        </div>
        {canDismiss && (
          <div className="flex items-center gap-1">
            {canApprove && (
              <Button
                size="sm"
                variant="destructive"
                disabled={busy}
                onClick={cancelAndRefund}
              >
                <AdminMessage id={"Cancel duplicate and refund"} />
              </Button>
            )}
            <Button
              size="icon-sm"
              variant="ghost"
              aria-label={text("Dismiss")}
              title={text("Dismiss: not a duplicate")}
              disabled={busy}
              onClick={dismiss}
            >
              <HugeiconsIcon icon={Cancel01Icon} className="size-4" />
            </Button>
          </div>
        )}
      </div>
      <div className="overflow-x-auto">
        <Table>
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              <TableHead className="text-muted-foreground" />
              <TableHead className="text-muted-foreground">
                <AdminMessage id={"Subscription"} />
              </TableHead>
              <TableHead className="text-muted-foreground">
                <AdminMessage id={"Started"} />
              </TableHead>
              <TableHead className="text-muted-foreground">
                <AdminMessage id={"Last charge"} />
              </TableHead>
              <TableHead className="text-right text-muted-foreground">
                <AdminMessage id={"Amount"} />
              </TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {(
              [
                ["duplicate", "Duplicate", d.duplicate],
                ["kept", "Kept", d.kept],
              ] as const
            ).map(([leg, label, s]) => (
              <TableRow key={leg} data-leg={leg}>
                <TableCell className="text-xs font-medium">
                  {text(label)}
                </TableCell>
                <TableCell>
                  <Link
                    className="font-mono text-xs underline-offset-2 hover:underline"
                    to={`/subscriptions/${s.subscription_id}`}
                  >
                    {shortId(s.subscription_id, 12)}
                  </Link>
                </TableCell>
                <TableCell className="tabular-nums">
                  {formatDay(s.started_at)}
                </TableCell>
                <TableCell className="tabular-nums">
                  {formatDay(s.last_charge_at)}
                </TableCell>
                <TableCell className="text-right tabular-nums">
                  {s.amount && s.currency
                    ? formatNativeAmount(s.amount, s.currency)
                    : "—"}
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      </div>
      <p className="text-sm" data-testid="duplicate-refund">
        <AdminMessage id={"To refund: "} />
        {d.refundable_count}{" "}
        {text(d.refundable_count === 1 ? "charge" : "charges")}, {refundTotal}
        {unrefundable > 0 && (
          <span className="text-muted-foreground">
            {" "}
            ({unrefundable} <AdminMessage id={"not refundable here"} />)
          </span>
        )}
      </p>
    </div>
  )
}

// DuplicateCustomer names an item's customer, linking to its page.
function DuplicateCustomer({ id }: { id: string }) {
  const { adminQueries } = useAdminServices()
  const { data } = useQuery(adminQueries.customer(id))
  return (
    <Link
      className="font-medium underline-offset-2 hover:underline"
      to={`/customers/${id}`}
      data-customer={id}
    >
      <CustomerName contact={data?.contact} />
    </Link>
  )
}
