import { Badge } from "#orba/components/ui/badge"
import { Button } from "#orba/components/ui/button"
import { Skeleton } from "#orba/components/ui/skeleton"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orba/components/ui/table"
import { errorText } from "#orba/lib/error-text"
import { formatDate, timeAgo } from "#orba/lib/format"
import { pspAccount, railName, toneClass } from "#orba/lib/psp-words"
import type { Connection, ProviderRead } from "#orck/wire"

import {
  catchUpText,
  connectionState,
  dailyReadText,
  hasReadProgress,
  readStatusText,
} from "./connections-model"

export function TableSkeletonRows({
  columns,
  name,
}: {
  columns: number
  name: string
}) {
  return (
    <>
      {Array.from({ length: 3 }, (_, ri) => (
        <TableRow
          key={ri}
          className="hover:bg-transparent"
          data-skeleton={ri === 0 ? name : undefined}
        >
          {Array.from({ length: columns }, (_, ci) => (
            <TableCell key={ci} className="py-3.5">
              <Skeleton className="h-4 w-full max-w-28" />
            </TableCell>
          ))}
        </TableRow>
      ))}
    </>
  )
}

export function ConnectionsHealthTable({
  error,
  loading,
  allConnections,
  visibleConnections,
  readsById,
  readsLoading,
  canUpdate,
  now,
  onRead,
}: {
  error: unknown
  loading: boolean
  allConnections: Connection[]
  visibleConnections: Connection[]
  readsById: Map<string, ProviderRead>
  readsLoading: boolean
  canUpdate: boolean
  now: number
  onRead: (pspId: string) => void
}) {
  return (
    <div className="overflow-x-auto rounded-md border">
      <Table>
        <TableHeader>
          <TableRow className="hover:bg-transparent">
            {[
              "Payment account",
              "Connection",
              "Webhooks",
              "Provider reads",
              "",
            ].map((h, i) => (
              <TableHead key={i} className="text-muted-foreground">
                {h && h}
              </TableHead>
            ))}
          </TableRow>
        </TableHeader>
        <TableBody>
          {error ? (
            <TableRow>
              <TableCell colSpan={5} className="text-destructive">
                {errorText(error).text}
              </TableCell>
            </TableRow>
          ) : loading ? (
            <TableSkeletonRows columns={5} name="connections" />
          ) : !allConnections.length ? (
            <TableRow>
              <TableCell colSpan={5} className="text-muted-foreground">
                No payment account yet: add one in Settings › Payment providers.
              </TableCell>
            </TableRow>
          ) : !visibleConnections.length ? (
            <TableRow>
              <TableCell colSpan={5} className="text-muted-foreground">
                No payment account matches this filter.
              </TableCell>
            </TableRow>
          ) : (
            visibleConnections.map((c) => {
              const read = readsById.get(c.psp.id)
              const canRead =
                canUpdate && !c.psp.archived && Boolean(read?.readable)
              return (
                <ConnectionRow
                  key={c.psp.id}
                  connection={c}
                  read={read}
                  readsLoading={readsLoading}
                  now={now}
                  onRead={canRead ? () => onRead(c.psp.id) : undefined}
                />
              )
            })
          )}
        </TableBody>
      </Table>
    </div>
  )
}

function ConnectionRow({
  connection: c,
  read,
  readsLoading,
  now,
  onRead,
}: {
  connection: Connection
  read?: ProviderRead
  readsLoading: boolean
  now: number
  onRead?: () => void
}) {
  const p = c.psp
  const f = p.freshness
  const s = connectionState(c)
  const account = pspAccount(p)
  return (
    <TableRow data-connection={p.key} data-psp={p.key}>
      <TableCell className="py-3">
        <span className="block font-medium">{p.key}</span>
        <span
          className="block text-xs text-muted-foreground"
          title={account.full}
        >
          {railName(p.rail)} · {account.text}
        </span>
      </TableCell>
      <TableCell className="max-w-80 py-3 whitespace-normal">
        <Badge
          variant="secondary"
          className={toneClass[s.tone]}
          data-testid="connection-state"
        >
          {s.label}
        </Badge>
        {s.detail && (
          <span className="mt-1 block text-xs text-muted-foreground">
            {s.detail}
          </span>
        )}
      </TableCell>
      <TableCell className="py-3 text-sm" data-testid="connection-webhooks">
        {c.webhooks.last_received_at ? (
          <span title={formatDate(c.webhooks.last_received_at)}>
            {"Last received "}
            {timeAgo(c.webhooks.last_received_at)}
          </span>
        ) : (
          <span className="text-muted-foreground">None received yet</span>
        )}
        {c.webhooks.errors > 0 && (
          <span className="text-held block text-xs">
            {c.webhooks.errors}
            {" refused or out of step since "}
            {new Date(c.webhooks.errors_since).toLocaleDateString()}
          </span>
        )}
      </TableCell>
      <TableCell
        className="max-w-96 py-3 text-sm whitespace-normal"
        data-testid="connection-reads"
      >
        {f.last_read_at ? (
          <span title={formatDate(f.last_read_at)}>
            {"Last read "}
            {timeAgo(f.last_read_at)}
          </span>
        ) : (
          <span className="text-muted-foreground">Never read</span>
        )}
        <span className="block text-xs text-muted-foreground" data-testid="read-status">
          {readStatusText(c, read)}
        </span>
        {read ? (
          hasReadProgress(c, read) ? (
            <div className="mt-1.5 space-y-0.5 text-xs text-muted-foreground">
              <div data-testid="catch-up">
                <span className="font-medium text-foreground">Catch-up:</span>{" "}
                {catchUpText(read, now)}
              </div>
              {read.readable && (
                <div data-testid="daily-read">
                  <span className="font-medium text-foreground">
                    Daily read:
                  </span>{" "}
                  {dailyReadText(read)}
                </div>
              )}
              {read.catch_up.queued > 0 ? (
                <div>
                  {`${read.catch_up.queued.toLocaleString()} reads queued`}
                  {read.catch_up.next_at &&
                  Date.parse(read.catch_up.next_at) > now
                    ? ` · the provider holds them until ${formatDate(read.catch_up.next_at)}`
                    : ""}
                </div>
              ) : (
                c.reads.queued > 0 && (
                  <div>
                    {c.reads.queued.toLocaleString()}
                    {" subscriptions waiting for a read"}
                  </div>
                )
              )}
            </div>
          ) : (
            <span className="mt-1 block text-xs text-muted-foreground">
              {`OpenRails does not read ${railName(p.rail)} accounts yet.`}
            </span>
          )
        ) : readsLoading ? (
          <Skeleton className="mt-1.5 h-3 w-40" />
        ) : (
          c.reads.queued > 0 && (
            <span className="block text-xs">
              {c.reads.queued.toLocaleString()}
              {" subscriptions waiting for a read"}
            </span>
          )
        )}
      </TableCell>
      <TableCell className="py-3 text-right whitespace-nowrap">
        {onRead && (
          <Button size="sm" variant="outline" onClick={onRead}>
            Read now
          </Button>
        )}
      </TableCell>
    </TableRow>
  )
}
