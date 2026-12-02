import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { useAdminContext, useAdminServices } from "#orck/admin/context"
import * as React from "react"
import { useQuery } from "@tanstack/react-query"
import { Link, useSearchParams } from "#orck/admin/router"

import { CursorPager } from "#orck/admin/components/cursor-pager"
import { StatusBadge } from "#orck/admin/components/status-badge"
import { Button } from "#orck/admin/components/ui/button"
import {
  Card,
  CardAction,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "#orck/admin/components/ui/card"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orck/admin/components/ui/table"
import {
  useMerchantConfig,
  useMerchantConfigUpdates,
} from "#orck/admin/lib/capabilities"
import { useUrlCursor } from "#orck/admin/lib/cursor-pages"
import { formatDate } from "#orck/admin/lib/format"
import { pspSubtitle, railName } from "#orck/admin/lib/psp-words"
import type { PSPImport, ProviderRead } from "#orck/client/generated/wire"
import { recordCount } from "./progress"
import { BookImportDialog } from "./book-import"
import {
  ProgressText,
  RECORD_STATES,
  ReadNowDialog,
  pspKey,
  recordStates,
  usePSPs,
} from "./shared"

export function ImportsPage() {
  return useMerchantConfig() ? <Imports /> : null
}

// Imports is Data › Provider imports: how far each payment account is read
// at its provider, its import runs, and Read now, the console's one manual
// refresh.
function Imports() {
  const { text } = useAdminUI()
  const { importQueries } = useAdminServices()
  const { activeMerchant } = useAdminContext()
  const canUpdate = useMerchantConfigUpdates()
  const [params] = useSearchParams()
  const focus = params.get("psp") ?? undefined
  const psps = usePSPs()
  const reads = useQuery(importQueries.providerReads())
  const paging = useUrlCursor(25)
  const { data, isPending, isFetching } = useQuery(
    importQueries.list(
      focus ? { psp: focus } : {},
      paging.size,
      paging.cursor || undefined
    )
  )
  const [reading, setReading] = React.useState<{ psp?: string }>()
  const [bookImport, setBookImport] = React.useState(false)
  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 className="text-xl font-semibold">
            <AdminMessage id="Provider imports" />
          </h1>
          <p className="text-sm text-muted-foreground">
            <AdminMessage id="OpenRails reads each payment account read-only: once, the subscriptions an import landed; then, each day, the account's new transactions." />
          </p>
        </div>
        {canUpdate && (
          <div className="flex flex-wrap gap-2">
            <Button variant="outline" onClick={() => setBookImport(true)}>
              <AdminMessage id="Import your data" />
            </Button>
            <Button onClick={() => setReading({ psp: focus })}>
              <AdminMessage id="Read now" />
            </Button>
          </div>
        )}
      </div>
      <section
        className="grid gap-3 md:grid-cols-2"
        aria-label={text("Provider reads")}
      >
        {(reads.data?.data ?? [])
          .filter((r) => !focus || r.psp.id === focus || r.psp.key === focus)
          .map((r) => (
            <ReadCard
              key={r.psp.id}
              read={r}
              onRead={
                canUpdate ? () => setReading({ psp: r.psp.id }) : undefined
              }
            />
          ))}
      </section>
      <h2 className="text-base font-semibold">
        <AdminMessage id="Import runs" />
      </h2>
      <div className="overflow-x-auto rounded-md border">
        <Table>
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              {["Started", "PSP", "Status", "Progress", "Records", "Refused"].map(
                (h) => (
                  <TableHead key={h} className="text-muted-foreground">
                    {text(h)}
                  </TableHead>
                )
              )}
            </TableRow>
          </TableHeader>
          <TableBody>
            {isPending ? (
              <TableRow>
                <TableCell colSpan={6}>
                  <AdminMessage id="Loading…" />
                </TableCell>
              </TableRow>
            ) : !data?.data.length ? (
              <TableRow>
                <TableCell colSpan={6} className="text-muted-foreground">
                  <AdminMessage id="No PSP has been pulled yet." />
                </TableCell>
              </TableRow>
            ) : (
              data.data.map((imp) => (
                <TableRow key={imp.id} data-import={imp.id}>
                  <TableCell>
                    <Link
                      className="underline"
                      to={`/data/provider-imports/${imp.id}`}
                    >
                      {formatDate(imp.created_at)}
                    </Link>
                  </TableCell>
                  <TableCell>{pspKey(psps.byId, imp.psp)}</TableCell>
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
        rows={data?.data.length ?? 0}
        nextCursor={data?.next_cursor}
        busy={isFetching}
      />
      {reading && (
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

// ReadCard is one payment account's reading: the catch-up as N of M with the
// time left at the last hour's pace, then the daily read.
function ReadCard({
  read,
  onRead,
}: {
  read: ProviderRead
  onRead?: () => void
}) {
  const { text } = useAdminUI()
  const [now] = React.useState(() => Date.now())
  const { psp, catch_up: up, daily_read: daily } = read
  return (
    <Card data-psp={psp.key}>
      <CardHeader>
        <CardTitle className="text-base font-semibold">{psp.key}</CardTitle>
        <CardDescription>{pspSubtitle(psp)}</CardDescription>
        {onRead && read.readable && (
          <CardAction>
            <Button size="sm" variant="outline" onClick={onRead}>
              <AdminMessage id="Read now" />
            </Button>
          </CardAction>
        )}
      </CardHeader>
      <CardContent className="grid gap-3 text-sm">
        {!read.readable ? (
          <p className="text-muted-foreground">
            {text(`OpenRails does not read ${railName(psp.rail)} accounts yet.`)}
          </p>
        ) : (
          <>
            <div data-testid="catch-up">
              <p className="font-medium">
                <AdminMessage id="Catch-up" />
              </p>
              <p>{catchUpText(read, now, text)}</p>
            </div>
            <div data-testid="daily-read">
              <p className="font-medium">
                <AdminMessage id="Daily read" />
              </p>
              <p>
                {daily.through
                  ? `${text("Read through")} ${formatDate(daily.through)}` +
                    (daily.transactions != null
                      ? ` · ${daily.transactions} ${text("transactions in its latest read")}`
                      : "") +
                    (daily.next_at
                      ? ` · ${text("next around")} ${formatDate(daily.next_at)}`
                      : "")
                  : text("Begins once the catch-up is read.")}
              </p>
            </div>
            {up.queued > 0 && (
              <p className="text-muted-foreground">
                {`${up.queued} ${text("reads queued")}`}
                {up.next_at && Date.parse(up.next_at) > now
                  ? ` · ${text("the provider holds them until")} ${formatDate(up.next_at)}`
                  : ""}
              </p>
            )}
          </>
        )}
      </CardContent>
    </Card>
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
      to={`/data/provider-imports/${imp.id}/records?state=blocked`}
    >
      {refused}
    </Link>
  )
}
