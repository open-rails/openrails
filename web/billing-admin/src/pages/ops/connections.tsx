import { AdminMessage, useAdminUI } from "#orba/ui-context"
import { useAdminContext, useAdminServices } from "#orba/context"
import * as React from "react"
import { useQuery } from "@tanstack/react-query"
import { Link, useSearchParams } from "#orba/router"

import { CursorPager } from "#orba/components/cursor-pager"
import { StatusBadge } from "#orba/components/status-badge"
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
import {
  useMerchantConfig,
  useMerchantConfigUpdates,
} from "#orba/lib/capabilities"
import { useUrlCursor } from "#orba/lib/cursor-pages"
import { errorText } from "#orba/lib/error-text"
import { formatDate, timeAgo } from "#orba/lib/format"
import {
  pspAccount,
  pspStatus,
  railName,
  toneClass,
  type Tone,
} from "#orba/lib/psp-words"
import type {
  Connection,
  PSP,
  PSPImport,
  ProviderRead,
} from "@openrails/billing-ui/wire"
import { BookImportDialog } from "#orba/pages/imports/book-import"
import { recordCount } from "#orba/pages/imports/progress"
import {
  ProgressText,
  RECORD_STATES,
  ReadNowDialog,
  pspKey,
  recordStates,
  usePSPs,
} from "#orba/pages/imports/shared"

export function ConnectionsPage() {
  return useMerchantConfig() ? <Connections /> : null
}

// state is a connection in a sentence: connected, or what holds it and why.
function state(c: Connection): { label: string; detail?: string; tone: Tone } {
  const p = c.psp
  const f = p.freshness
  if (p.archived || p.status === "archived" || p.status === "draining") {
    return {
      label: "Archived",
      detail: "Historical only: reads and writes are paused.",
      tone: "muted",
    }
  }
  switch (p.status) {
    case "not_configured":
      return {
        label: "Credentials missing: reads and payments are held",
        detail: pspStatus(p).reason,
        tone: "held",
      }
    case "credentials_rejected":
      return {
        label: "Credentials rejected: reads and payments are held",
        detail: p.status_reason ?? undefined,
        tone: "held",
      }
  }
  switch (f.cause) {
    case "unreachable":
      return {
        label: "Provider not answering",
        detail: `Since ${formatDate(f.failing_since)}. Reads retry on their own.`,
        tone: "held",
      }
    case "credentials_refused":
      return {
        label: "Credentials rejected on the last read",
        detail: `Since ${formatDate(f.failing_since)}.`,
        tone: "held",
      }
    case "not_configured":
      return { label: "Credentials missing: reads are held", tone: "held" }
    case "catching_up":
      return {
        label: "Catching up",
        detail: `Reading what happened since ${formatDate(f.known_through)}.`,
        tone: "muted",
      }
    case "webhooks_silent":
      return {
        label: "Webhooks silent",
        detail:
          "Reads work but no webhook arrives: register the webhook endpoint at the provider again.",
        tone: "held",
      }
  }
  return { label: "Connected", tone: "settled" }
}

// Connections is each payment account's link to its provider: connection
// health, webhooks, provider reads (catch-up and daily read), and import runs.
function Connections() {
  const { text } = useAdminUI()
  const { adminQueries, importQueries } = useAdminServices()
  const { activeMerchant } = useAdminContext()
  const canUpdate = useMerchantConfigUpdates()
  const [params, setParams] = useSearchParams()
  const focus = params.get("psp")?.trim() || undefined
  const paging = useUrlCursor(25)

  const connections = useQuery(adminQueries.connections())
  const reads = useQuery(importQueries.providerReads())
  const psps = usePSPs()

  const allConnections = React.useMemo(
    () => connections.data?.data ?? [],
    [connections.data]
  )
  const readsById = React.useMemo(
    () => new Map((reads.data?.data ?? []).map((r) => [r.psp.id, r])),
    [reads.data]
  )
  const pspById = React.useMemo(() => {
    const map = new Map<string, PSP>(psps.byId)
    for (const c of allConnections) map.set(c.psp.id, c.psp)
    for (const r of reads.data?.data ?? []) map.set(r.psp.id, r.psp)
    return map
  }, [psps.byId, allConnections, reads.data])

  const focusedConnection = focus
    ? allConnections.find((c) => c.psp.id === focus || c.psp.key === focus)
    : undefined
  const focusedImportPsp = focusedConnection?.psp.id ?? focus

  const imports = useQuery(
    importQueries.list(
      focus ? { psp: focus } : {},
      paging.size,
      paging.cursor || undefined
    )
  )

  const [reading, setReading] = React.useState<{ psp?: string }>()
  const [bookImport, setBookImport] = React.useState(false)
  const [now] = React.useState(() => Date.now())

  const connectionsLoading =
    connections.isPending ||
    connections.isLoading ||
    (!connections.data && connections.isFetching) ||
    (!connections.data && !connections.error)
  const readsLoading =
    reads.isPending ||
    reads.isLoading ||
    (!reads.data && reads.isFetching) ||
    (!reads.data && !reads.error)
  const importsLoading =
    imports.isPending ||
    imports.isLoading ||
    (!imports.data && imports.isFetching) ||
    (!imports.data && !imports.error) ||
    (imports.isPlaceholderData &&
      imports.isFetching &&
      !imports.data?.data.length)

  const visibleConnections = focus
    ? allConnections.filter((c) => c.psp.id === focus || c.psp.key === focus)
    : allConnections
  const importRows = imports.data?.data ?? []
  const focusLabel =
    focusedConnection?.psp.key ??
    (focus ? pspKey(pspById, focus) : undefined) ??
    focus

  return (
    <div className="flex flex-col gap-6">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 className="text-2xl font-semibold tracking-tight">
            <AdminMessage id="Connections" />
          </h1>
          <p className="text-sm text-muted-foreground">
            <AdminMessage id="Each payment account's link to its provider: connection health, webhooks, provider reads, and import runs." />
          </p>
        </div>
        {canUpdate && (
          <div className="flex flex-wrap gap-2">
            <Button variant="outline" onClick={() => setBookImport(true)}>
              <AdminMessage id="Import your data" />
            </Button>
            <Button onClick={() => setReading({ psp: focusedImportPsp })}>
              <AdminMessage id="Read now" />
            </Button>
          </div>
        )}
      </div>

      {focus && (
        <div
          className="flex flex-wrap items-center justify-between gap-2 rounded-md border bg-muted/40 px-3 py-2 text-sm"
          data-testid="connections-psp-filter"
        >
          <span>
            <AdminMessage id="Filtered to " />
            <span className="font-medium">{focusLabel}</span>
          </span>
          <Button
            size="sm"
            variant="ghost"
            onClick={() => {
              const next = new URLSearchParams(params)
              next.delete("psp")
              next.delete("cursor")
              setParams(next)
            }}
          >
            <AdminMessage id="Show all connections" />
          </Button>
        </div>
      )}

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
                  {h && text(h)}
                </TableHead>
              ))}
            </TableRow>
          </TableHeader>
          <TableBody>
            {connections.error ? (
              <TableRow>
                <TableCell colSpan={5} className="text-destructive">
                  {text(errorText(connections.error).text)}
                </TableCell>
              </TableRow>
            ) : connectionsLoading ? (
              <TableSkeletonRows columns={5} name="connections" />
            ) : !allConnections.length ? (
              <TableRow>
                <TableCell colSpan={5} className="text-muted-foreground">
                  <AdminMessage id="No payment account yet: add one in Settings › PSPs." />
                </TableCell>
              </TableRow>
            ) : !visibleConnections.length ? (
              <TableRow>
                <TableCell colSpan={5} className="text-muted-foreground">
                  <AdminMessage id="No payment account matches this filter." />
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
                    onRead={
                      canRead ? () => setReading({ psp: c.psp.id }) : undefined
                    }
                  />
                )
              })
            )}
          </TableBody>
        </Table>
      </div>

      <section className="flex flex-col gap-3" aria-label={text("Import runs")}>
        <h2 className="text-base font-semibold">
          <AdminMessage id="Import runs" />
        </h2>
        <div className="overflow-x-auto rounded-md border">
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                {[
                  "Started",
                  "PSP",
                  "Status",
                  "Progress",
                  "Records",
                  "Refused",
                ].map((h) => (
                  <TableHead key={h} className="text-muted-foreground">
                    {text(h)}
                  </TableHead>
                ))}
              </TableRow>
            </TableHeader>
            <TableBody>
              {imports.error ? (
                <TableRow>
                  <TableCell colSpan={6} className="text-destructive">
                    {text(errorText(imports.error).text)}
                  </TableCell>
                </TableRow>
              ) : importsLoading ? (
                <TableSkeletonRows columns={6} name="imports" />
              ) : !importRows.length ? (
                <TableRow>
                  <TableCell colSpan={6} className="text-muted-foreground">
                    <AdminMessage id="No PSP has been pulled yet." />
                  </TableCell>
                </TableRow>
              ) : (
                importRows.map((imp) => (
                  <TableRow key={imp.id} data-import={imp.id}>
                    <TableCell>
                      <Link
                        className="underline"
                        to={`/data/provider-imports/${imp.id}`}
                      >
                        {formatDate(imp.created_at)}
                      </Link>
                    </TableCell>
                    <TableCell>{pspKey(pspById, imp.psp)}</TableCell>
                    <TableCell>
                      <StatusBadge status={imp.status} />
                    </TableCell>
                    <TableCell className="text-sm">
                      <ProgressText imp={imp} />
                    </TableCell>
                    <TableCell className="text-sm">
                      <CountsText imp={imp} />
                    </TableCell>
                    <TableCell className="text-sm" data-testid="refused">
                      <RefusedLink imp={imp} />
                    </TableCell>
                  </TableRow>
                ))
              )}
            </TableBody>
          </Table>
        </div>
        <CursorPager
          pages={paging}
          rows={importRows.length}
          nextCursor={imports.data?.next_cursor}
          busy={imports.isFetching}
        />
      </section>

      {canUpdate && reading && (
        <ReadNowDialog
          psp={reading.psp}
          onClose={() => setReading(undefined)}
        />
      )}
      {canUpdate && bookImport && (
        <BookImportDialog
          key={activeMerchant.id}
          onClose={() => setBookImport(false)}
        />
      )}
    </div>
  )
}

function TableSkeletonRows({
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
  const { text } = useAdminUI()
  const p = c.psp
  const f = p.freshness
  const s = state(c)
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
          {text(s.label)}
        </Badge>
        {s.detail && (
          <span className="mt-1 block text-xs text-muted-foreground">
            {text(s.detail)}
          </span>
        )}
      </TableCell>
      <TableCell className="py-3 text-sm" data-testid="connection-webhooks">
        {c.webhooks.last_received_at ? (
          <span title={formatDate(c.webhooks.last_received_at)}>
            {text("Last received ")}
            {timeAgo(c.webhooks.last_received_at)}
          </span>
        ) : (
          <span className="text-muted-foreground">
            <AdminMessage id="None received yet" />
          </span>
        )}
        {c.webhooks.errors > 0 && (
          <span className="block text-xs text-held">
            {c.webhooks.errors}
            {text(" refused or out of step since ")}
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
            {text("Last read ")}
            {timeAgo(f.last_read_at)}
          </span>
        ) : (
          <span className="text-muted-foreground">
            <AdminMessage id="Never read" />
          </span>
        )}
        <span className="block text-xs text-muted-foreground">
          {f.current
            ? text("Up to date")
            : f.known_through
              ? `${text("Complete through ")}${formatDate(f.known_through)}`
              : text("Nothing read yet")}
        </span>
        {read ? (
          read.readable ? (
            <div className="mt-1.5 space-y-0.5 text-xs text-muted-foreground">
              <div data-testid="catch-up">
                <span className="font-medium text-foreground">
                  <AdminMessage id="Catch-up" />:
                </span>{" "}
                {catchUpText(read, now, text)}
              </div>
              <div data-testid="daily-read">
                <span className="font-medium text-foreground">
                  <AdminMessage id="Daily read" />:
                </span>{" "}
                {dailyReadText(read, text)}
              </div>
              {read.catch_up.queued > 0 ? (
                <div>
                  {`${read.catch_up.queued} ${text("reads queued")}`}
                  {read.catch_up.next_at &&
                  Date.parse(read.catch_up.next_at) > now
                    ? ` · ${text("the provider holds them until")} ${formatDate(read.catch_up.next_at)}`
                    : ""}
                </div>
              ) : (
                c.reads.queued > 0 && (
                  <div>
                    {c.reads.queued.toLocaleString()}
                    {text(" subscriptions waiting for a read")}
                  </div>
                )
              )}
            </div>
          ) : (
            <span className="mt-1 block text-xs text-muted-foreground">
              {text(
                `OpenRails does not read ${railName(p.rail)} accounts yet.`
              )}
            </span>
          )
        ) : readsLoading ? (
          <Skeleton className="mt-1.5 h-3 w-40" />
        ) : (
          c.reads.queued > 0 && (
            <span className="block text-xs">
              {c.reads.queued.toLocaleString()}
              {text(" subscriptions waiting for a read")}
            </span>
          )
        )}
      </TableCell>
      <TableCell className="py-3 text-right whitespace-nowrap">
        {onRead && (
          <Button size="sm" variant="outline" onClick={onRead}>
            <AdminMessage id="Read now" />
          </Button>
        )}
      </TableCell>
    </TableRow>
  )
}

// catchUpText is "120 of 400 subscriptions read · about 3 h left".
function catchUpText(
  read: ProviderRead,
  now: number,
  text: (s: string) => string
) {
  const up = read.catch_up
  if (up.total === 0) return text("No imported subscription waits for a read.")
  const done = `${up.read} ${text("of")} ${up.total} ${text("subscriptions read")}`
  if (up.read >= up.total) return `${text("Caught up:")} ${done}`
  if (!up.finishes_at) return done
  return `${done} · ${text("about")} ${timeLeft(up.finishes_at, now)} ${text("left")}`
}

function dailyReadText(read: ProviderRead, text: (s: string) => string) {
  const daily = read.daily_read
  if (!daily.through) return text("Begins once the catch-up is read.")
  return (
    `${text("Read through")} ${formatDate(daily.through)}` +
    (daily.transactions != null
      ? ` · ${daily.transactions} ${text("transactions in its latest read")}`
      : "") +
    (daily.next_at
      ? ` · ${text("next around")} ${formatDate(daily.next_at)}`
      : "")
  )
}

// timeLeft is the time from now until at, in hours and minutes.
function timeLeft(at: string, now: number) {
  const minutes = Math.max(1, Math.round((Date.parse(at) - now) / 60_000))
  if (minutes < 60) return `${minutes} min`
  const hours = Math.floor(minutes / 60)
  const rest = minutes % 60
  return rest ? `${hours} h ${rest} min` : `${hours} h`
}

function CountsText({ imp }: { imp: PSPImport }) {
  const { text } = useAdminUI()
  const parts = recordStates
    .map((s) => [s, recordCount(imp, s)] as const)
    .filter(([, n]) => n > 0)
  if (!parts.length) return <>—</>
  return (
    <>
      {parts.map(([s, n]) => `${n} ${text(RECORD_STATES[s][0])}`).join(" · ")}
    </>
  )
}

// RefusedLink is how many of a run's rows did not land, linking to them.
function RefusedLink({ imp }: { imp: PSPImport }) {
  const refused = recordCount(imp, "blocked")
  if (!refused) return <>—</>
  return (
    <Link
      className="underline"
      to={`/data/provider-imports/${imp.id}/records?status=blocked`}
    >
      {refused}
    </Link>
  )
}
