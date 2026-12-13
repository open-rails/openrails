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
import {
  credentialLabel,
  missingWebhookCredential,
  pspAccount,
  railName,
  toneClass,
} from "#orba/lib/psp-words"
import type { Connection, ProviderRead } from "#orck/wire"

import {
  catchUpText,
  connectionState,
  dailyReadText,
  formatVolumeAmount,
  hasReadProgress,
  isCatchUpStalled,
  readFailureText,
  readHeadlineText,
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
  canReadMetrics,
  metricsError,
  chargesError,
  volumeError,
  chargesLoading,
  volumeLoading,
  chargesByPSP,
  volumeByPSP,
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
  canReadMetrics: boolean
  metricsError: unknown
  chargesError: unknown
  volumeError: unknown
  chargesLoading: boolean
  volumeLoading: boolean
  chargesByPSP: Map<string, number | null>
  volumeByPSP: Map<string, { currency: string; amount: string }[]>
  now: number
  onRead: (pspId: string) => void
}) {
  return (
    <div className="flex flex-col gap-3">
      {metricsError ? (
        <div
          role="alert"
          className="rounded-md border border-destructive/40 bg-destructive/5 px-3 py-2 text-sm text-destructive"
        >
          {errorText(metricsError).text}
        </div>
      ) : null}
      {!canReadMetrics && (
        <p className="text-xs text-muted-foreground">
          30-day charge and volume metrics require metrics read access.
        </p>
      )}
      <div className="overflow-x-auto rounded-md border">
        <Table>
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              {[
                "Payment account",
                "Status",
                "Webhooks",
                "Provider reads",
                "30d activity",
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
                <TableCell colSpan={6} className="text-destructive">
                  {errorText(error).text}
                </TableCell>
              </TableRow>
            ) : loading ? (
              <TableSkeletonRows columns={6} name="connections" />
            ) : !allConnections.length ? (
              <TableRow>
                <TableCell colSpan={6} className="text-muted-foreground">
                  No payment account yet: add one in Settings › Payment
                  providers.
                </TableCell>
              </TableRow>
            ) : !visibleConnections.length ? (
              <TableRow>
                <TableCell colSpan={6} className="text-muted-foreground">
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
                    canReadMetrics={canReadMetrics}
                    chargesError={chargesError}
                    volumeError={volumeError}
                    chargesLoading={chargesLoading}
                    volumeLoading={volumeLoading}
                    charges={
                      chargesByPSP.has(c.psp.id)
                        ? (chargesByPSP.get(c.psp.id) ?? null)
                        : c.psp.freshness.has_data &&
                            !c.psp.freshness.current &&
                            !c.psp.freshness.known_through
                          ? null
                          : 0
                    }
                    volumes={volumeByPSP.get(c.psp.id) ?? []}
                    now={now}
                    onRead={canRead ? () => onRead(c.psp.id) : undefined}
                  />
                )
              })
            )}
          </TableBody>
        </Table>
      </div>
    </div>
  )
}

function ConnectionRow({
  connection: c,
  read,
  readsLoading,
  canReadMetrics,
  chargesError,
  volumeError,
  chargesLoading,
  volumeLoading,
  charges,
  volumes,
  now,
  onRead,
}: {
  connection: Connection
  read?: ProviderRead
  readsLoading: boolean
  canReadMetrics: boolean
  chargesError: unknown
  volumeError: unknown
  chargesLoading: boolean
  volumeLoading: boolean
  charges: number | null
  volumes: { currency: string; amount: string }[]
  now: number
  onRead?: () => void
}) {
  const p = c.psp
  const f = p.freshness
  const s = connectionState(c)
  const account = pspAccount(p)
  const failureText = readFailureText(c)
  const stalled = !failureText && isCatchUpStalled(read, now)
  const headline = readHeadlineText(c, read)
  const activeSubs = c.active_subscriptions ?? 0
  const missingWebhook = missingWebhookCredential(p)
  const showReadProgress = Boolean(read && hasReadProgress(c, read))
  const isUnreadableRail = Boolean(read && !showReadProgress)
  const catchUpShowsProgress =
    showReadProgress &&
    !f.last_read_at &&
    Boolean(read && read.catch_up.total > 0)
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
      <TableCell className="max-w-72 py-3 whitespace-normal">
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
        {p.rail === "solana" ? (
          <span className="text-muted-foreground">Not used (on-chain)</span>
        ) : c.webhooks.last_received_at ? (
          <span title={formatDate(c.webhooks.last_received_at)}>
            {"Last received "}
            {timeAgo(c.webhooks.last_received_at)}
          </span>
        ) : missingWebhook &&
          p.status !== "not_configured" &&
          c.webhooks.errors === 0 ? (
          <span
            className="text-muted-foreground"
            title={`${credentialLabel(missingWebhook)} not set`}
          >
            Off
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
        {isUnreadableRail ? (
          <>
            {failureText && (
              <div
                data-testid="read-failure"
                className="text-held text-xs font-medium"
              >
                {failureText}
              </div>
            )}
            <span className="block text-xs text-muted-foreground">
              {`OpenRails does not poll ${railName(p.rail)} accounts yet.`}
            </span>
          </>
        ) : (
          <>
            {f.last_read_at ? (
              <span title={headline.title}>
                {"Last read "}
                {timeAgo(f.last_read_at)}
              </span>
            ) : !catchUpShowsProgress ? (
              <span
                className={
                  headline.muted ? "text-muted-foreground" : undefined
                }
              >
                {headline.text}
              </span>
            ) : null}
            <span
              className={`block text-xs ${stalled || failureText ? "text-held font-medium" : "text-muted-foreground"}`}
              data-testid="read-status"
            >
              {readStatusText(c, read)}
              {stalled && !showReadProgress ? " · stalled" : ""}
            </span>
            {read ? (
              <div className="mt-1.5 space-y-0.5 text-xs text-muted-foreground">
                <div
                  data-testid="catch-up"
                  className={stalled || failureText ? "text-held" : undefined}
                >
                  <span className="font-medium text-foreground">Catch-up:</span>{" "}
                  {catchUpText(read, now, failureText)}
                </div>
                {failureText && (
                  <div
                    data-testid="read-failure"
                    className="text-held font-medium"
                  >
                    {failureText}
                  </div>
                )}
                {read.readable && (
                  <div data-testid="daily-read">
                    <span className="font-medium text-foreground">
                      Hourly read:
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
            ) : readsLoading ? (
              <Skeleton className="mt-1.5 h-3 w-40" />
            ) : (
              <>
                {failureText && (
                  <div
                    data-testid="read-failure"
                    className="text-held mt-1 text-xs font-medium"
                  >
                    {failureText}
                  </div>
                )}
                {c.reads.queued > 0 && (
                  <span className="block text-xs">
                    {c.reads.queued.toLocaleString()}
                    {" subscriptions waiting for a read"}
                  </span>
                )}
              </>
            )}
          </>
        )}
      </TableCell>
      <TableCell className="py-3 text-sm tabular-nums whitespace-nowrap">
        <div className="grid gap-0.5">
          <div data-testid="psp-30d-volume" className="font-medium">
            {!canReadMetrics || volumeError ? (
              <span className="font-normal text-muted-foreground">—</span>
            ) : volumeLoading ? (
              <Skeleton className="h-4 w-20" />
            ) : volumes.length > 0 ? (
              <div className="grid gap-0.5">
                {volumes.map((v) => (
                  <span key={v.currency}>
                    {formatVolumeAmount(v.amount, v.currency)}
                  </span>
                ))}
              </div>
            ) : (
              <span className="font-normal text-muted-foreground">—</span>
            )}
          </div>
          <div className="text-xs text-muted-foreground">
            <span data-testid="psp-30d-charges">
              {!canReadMetrics || chargesError ? (
                "—"
              ) : chargesLoading ? (
                <Skeleton
                  className="inline-block h-3 w-12 align-middle"
                  data-skeleton="psp-metrics"
                />
              ) : charges === null ? (
                "—"
              ) : (
                `${charges.toLocaleString()} ${charges === 1 ? "charge" : "charges"}`
              )}
            </span>
            {" · "}
            <span data-testid="psp-active-subscriptions">
              {`${activeSubs.toLocaleString()} active ${activeSubs === 1 ? "sub" : "subs"}`}
            </span>
          </div>
        </div>
      </TableCell>
      <TableCell className="py-3 text-right whitespace-nowrap">
        {onRead && (
          <Button size="sm" variant="outline" onClick={onRead}>
            Reconcile now
          </Button>
        )}
      </TableCell>
    </TableRow>
  )
}
