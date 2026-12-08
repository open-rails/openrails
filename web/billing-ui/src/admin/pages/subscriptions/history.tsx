import { AdminMessage, useAdminUI } from "#orba/ui-context"
import { useAdminServices } from "#orba/context"
import { useQuery } from "@tanstack/react-query"

import { CursorPager } from "#orba/components/cursor-pager"
import { statusLabel } from "#orba/components/status-badge"
import {
  Card,
  CardContent,
  CardHeader,
  CardTitle,
} from "#orba/components/ui/card"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orba/components/ui/table"
import { useUrlCursor } from "#orba/lib/cursor-pages"
import {
  formatDate,
  formatDay,
  formatNativeAmount,
} from "#orba/lib/format"
import type {
  SubscriptionHistoryEntry,
  SubscriptionHistoryTransition,
} from "#orck/wire"

import {
  primaryStatusLabel,
  subStatusLabel,
  syncStatusLabel,
} from "./status"

const firstOutcome: Record<string, string> = {
  approved: "Paid",
  declined: "Declined",
  refused: "Refused",
  error: "Error",
  missed: "Missed",
  pending: "Pending",
}

const renewalOutcome: Record<string, string> = {
  collected: "Collected",
  lost: "Lost",
  open: "Open",
}

const recoveredBy: Record<string, string> = {
  dunning_retry: "A retry",
  customer_retry: "The member's retry",
  updated_card: "A new card",
  late_provider_charge: "A late provider charge",
}

// SubscriptionRenewals is each period that came due: its first try, the
// retries after it, how it ended and what collected it.
export function SubscriptionRenewals({
  subscriptionId,
}: {
  subscriptionId: string
}) {
  const { adminQueries } = useAdminServices()
  const { text } = useAdminUI()
  const pages = useUrlCursor(25, "renewals")
  const { data, isFetching } = useQuery(
    adminQueries.cycles(
      { subscription_id: subscriptionId },
      pages.size,
      pages.cursor || undefined
    )
  )
  // A list names no attempts: they are counted from the subscription's own.
  const { data: attempts } = useQuery(
    adminQueries.attempts({ subscription_id: subscriptionId }, 100)
  )
  const tries = new Map<string, number>()
  for (const a of attempts?.data ?? [])
    if (a.renewal_due_at) {
      const due = new Date(a.renewal_due_at).getTime().toString()
      tries.set(due, (tries.get(due) ?? 0) + 1)
    }
  const renewals = data?.data ?? []
  return (
    <Card data-section="renewals">
      <CardHeader>
        <CardTitle className="text-sm">
          <AdminMessage id={"Renewals"} />
        </CardTitle>
      </CardHeader>
      <CardContent className="grid gap-3">
        {renewals.length === 0 ? (
          <p className="text-sm text-muted-foreground">
            <AdminMessage id={"No renewal has come due."} />
          </p>
        ) : (
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                {[
                  "Due",
                  "Amount",
                  "First try",
                  "Retries",
                  "Outcome",
                  "Recovered by",
                ].map((h) => (
                  <TableHead key={h} className="text-muted-foreground">
                    {text(h)}
                  </TableHead>
                ))}
              </TableRow>
            </TableHeader>
            <TableBody>
              {renewals.map((r) => (
                <TableRow key={r.id}>
                  <TableCell className="tabular-nums">
                    {formatDay(r.due_at)}
                  </TableCell>
                  <TableCell className="tabular-nums">
                    {formatNativeAmount(r.amount, r.currency)}
                  </TableCell>
                  <TableCell>
                    {text(firstOutcome[r.first_outcome] ?? statusLabel(r.first_outcome))}
                  </TableCell>
                  <TableCell className="tabular-nums">
                    {Math.max(
                      (tries.get(new Date(r.due_at).getTime().toString()) ??
                        0) - 1,
                      0
                    )}
                  </TableCell>
                  <TableCell>
                    {text(renewalOutcome[r.outcome] ?? statusLabel(r.outcome))}
                  </TableCell>
                  <TableCell>
                    {r.recovered_by
                      ? text(recoveredBy[r.recovered_by] ?? statusLabel(r.recovered_by))
                      : "—"}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
        <CursorPager
          pages={pages}
          rows={renewals.length}
          nextCursor={data?.next_cursor}
          busy={isFetching}
        />
      </CardContent>
    </Card>
  )
}

function transitionState(
  status: SubscriptionHistoryTransition["to_status"],
  subStatus: SubscriptionHistoryTransition["to_sub_status"],
  text: (m: string) => string
): string {
  const primary = text(primaryStatusLabel(status))
  const detail = subStatus ? subStatusLabel(subStatus) : null
  return detail ? `${primary} · ${text(detail)}` : primary
}

function transitionSyncDetail(
  t: SubscriptionHistoryTransition,
  text: (m: string) => string
): string | null {
  if (
    t.from_sync_status &&
    t.to_sync_status &&
    t.from_sync_status !== t.to_sync_status
  ) {
    return `${text("Sync")}: ${text(syncStatusLabel(t.from_sync_status))} → ${text(syncStatusLabel(t.to_sync_status))}`
  }
  if (
    !t.from_sync_status &&
    t.to_sync_status &&
    t.to_sync_status !== "verified"
  ) {
    return `${text("Sync")}: ${text(syncStatusLabel(t.to_sync_status))}`
  }
  return null
}

// historyLine says in words what one recorded fact was.
function historyLine(
  e: SubscriptionHistoryEntry,
  text: (m: string) => string
): { what: string; detail: string } {
  if (e.transition) {
    const t = e.transition
    const to = transitionState(t.to_status, t.to_sub_status, text)
    return {
      what: t.from_status
        ? `${transitionState(t.from_status, t.from_sub_status, text)} → ${to}`
        : `${text("Recorded as")} ${to}`,
      detail: [
        transitionSyncDetail(t, text),
        !t.to_sub_status && t.cancel_type && text(statusLabel(t.cancel_type)),
        t.to_period_end && `${text("paid through")} ${formatDay(t.to_period_end)}`,
      ]
        .filter(Boolean)
        .join(" · "),
    }
  }
  if (e.attempt) {
    const a = e.attempt
    return {
      what: `${text(statusLabel(a.kind))} ${text(statusLabel(a.outcome).toLowerCase())}`,
      detail: [
        formatNativeAmount(a.amount, a.currency),
        a.reason && text(statusLabel(a.reason)),
      ]
        .filter(Boolean)
        .join(" · "),
    }
  }
  if (e.change)
    return {
      what: text(statusLabel(e.change.kind)),
      detail: e.change.decision ? text(statusLabel(e.change.decision)) : "",
    }
  if (e.operation) {
    const o = e.operation
    return {
      what: text(statusLabel(o.kind)),
      detail: [
        text(statusLabel(o.status)),
        o.executed_at && `${text("executed")} ${formatDate(o.executed_at)}`,
        o.reason,
      ]
        .filter(Boolean)
        .join(" · "),
    }
  }
  return { what: text(statusLabel(e.kind)), detail: "" }
}

// SubscriptionHistory is what OpenRails recorded of a subscription, newest
// first, and what its record cannot say.
export function SubscriptionHistory({
  subscriptionId,
}: {
  subscriptionId: string
}) {
  const { adminQueries } = useAdminServices()
  const { text } = useAdminUI()
  const pages = useUrlCursor(25, "history")
  const { data, isFetching } = useQuery(
    adminQueries.subscriptionHistory(
      subscriptionId,
      pages.size,
      pages.cursor || undefined
    )
  )
  const events = data?.events.data ?? []
  return (
    <Card data-section="history">
      <CardHeader>
        <CardTitle className="text-sm">
          <AdminMessage id={"Billing history"} />
        </CardTitle>
      </CardHeader>
      <CardContent className="grid gap-3">
        {events.length === 0 ? (
          <p className="text-sm text-muted-foreground">
            <AdminMessage id={"Nothing recorded yet."} />
          </p>
        ) : (
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                {["When", "What happened", "Details"].map((h) => (
                  <TableHead key={h} className="text-muted-foreground">
                    {text(h)}
                  </TableHead>
                ))}
              </TableRow>
            </TableHeader>
            <TableBody>
              {events.map((e) => {
                const line = historyLine(e, text)
                return (
                  <TableRow key={e.id}>
                    <TableCell className="tabular-nums">
                      {formatDate(e.at)}
                    </TableCell>
                    <TableCell>{line.what}</TableCell>
                    <TableCell className="text-muted-foreground">
                      {line.detail || "—"}
                    </TableCell>
                  </TableRow>
                )
              })}
            </TableBody>
          </Table>
        )}
        {data?.coverage.gaps.includes("unrecorded_older_changes") && (
          <p className="text-xs text-muted-foreground">
            <AdminMessage
              id={
                "What happened before OpenRails recorded this subscription is not shown."
              }
            />
          </p>
        )}
        <CursorPager
          pages={pages}
          rows={events.length}
          nextCursor={data?.events.next_cursor}
          busy={isFetching}
        />
      </CardContent>
    </Card>
  )
}
