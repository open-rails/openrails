import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { STAT_TILES_4 } from "#orck/admin/lib/tile-grids"
import { useAdminServices } from "#orck/admin/context"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Link, useSearchParams } from "#orck/admin/router"

import { CursorPager } from "#orck/admin/components/cursor-pager"
import { StatusBadge } from "#orck/admin/components/status-badge"
import { Button } from "#orck/admin/components/ui/button"
import {
  Card,
  CardContent,
  CardHeader,
  CardTitle,
} from "#orck/admin/components/ui/card"
import { Label } from "#orck/admin/components/ui/label"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orck/admin/components/ui/table"
import type { AccessReportLineFilter } from "#orck/admin/lib/api/endpoints"
import {
  useMerchantConfig,
  usePendingActions,
  usePendingActionsUpdates,
} from "#orck/admin/lib/capabilities"
import { useUrlCursor } from "#orck/admin/lib/cursor-pages"
import { errorText } from "#orck/admin/lib/error-text"
import { formatDate, formatNativeAmount, shortId } from "#orck/admin/lib/format"
import { selectClass } from "#orck/admin/pages/imports/shared"
import type {
  AccessAmount,
  AccessReport,
  AccessReportLine,
} from "#orck/client/generated/wire"

type Verdict = AccessReportLine["verdict"]

const VERDICTS: Record<Verdict, string> = {
  conflict: "Conflict",
  ended: "Provider-confirmed ended",
  legacy_claim: "Legacy claim only",
  unread: "Unknown: no provider read",
  current: "Provider-confirmed current",
}

const day = (iso: string | null) => (iso ? iso.slice(0, 10) : "—")

const amounts = (list: AccessAmount[]) =>
  list.length
    ? list.map((a) => formatNativeAmount(a.amount, a.currency)).join(", ")
    : "0"

export function AccessReportPage() {
  return usePendingActions() ? <AccessReportView /> : null
}

// AccessReportView is the merchant's access report: who holds access, and
// what each provider says of it against what OpenRails records.
function AccessReportView() {
  const { text } = useAdminUI()
  const { adminQueries, adminMutations } = useAdminServices()
  const queryClient = useQueryClient()
  const canRun = usePendingActionsUpdates()
  const config = useMerchantConfig()
  const { data: psps } = useQuery({ ...adminQueries.psps(), enabled: config })
  const psp = (id: string) =>
    psps?.data.find((p) => p.id === id)?.key ?? shortId(id, 12)
  const report = useQuery(adminQueries.accessReport())
  const start = useMutation(adminMutations.startAccessReport(queryClient))
  const running = report.data?.status === "running"
  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 className="text-2xl font-semibold tracking-tight">
            <AdminMessage id="Access report" />
          </h1>
          <p className="text-sm text-muted-foreground">
            <AdminMessage id="Every subscription holding access, read from its provider and sorted by the evidence. It changes nothing: its ends and access changes are proposals you approve or deny in Pending actions." />
          </p>
        </div>
        {canRun && (
          <Button
            disabled={start.isPending || running}
            onClick={() => start.mutate()}
          >
            {running
              ? text("Reading…")
              : report.data
                ? text("Read again")
                : text("Run report")}
          </Button>
        )}
      </div>
      {start.error && (
        <p role="alert" className="text-sm text-destructive">
          {text(errorText(start.error).text)}
        </p>
      )}
      {report.error ? (
        <p role="alert" className="text-sm text-destructive">
          {text(errorText(report.error).text)}
        </p>
      ) : report.isPending ? (
        <p role="status" className="text-sm text-muted-foreground">
          <AdminMessage id="Loading…" />
        </p>
      ) : !report.data ? (
        <p className="text-sm text-muted-foreground">
          <AdminMessage id="No access report has run for this merchant." />
        </p>
      ) : (
        <>
          <Summary report={report.data} psp={psp} />
          <Lines psp={psp} />
        </>
      )}
    </div>
  )
}

function Summary({
  report,
  psp,
}: {
  report: AccessReport
  psp: (id: string) => string
}) {
  const { text } = useAdminUI()
  const t = report.totals
  return (
    <section className="flex flex-col gap-3">
      <p className="text-sm">
        <StatusBadge status={report.status} /> {text("Started ")}
        {formatDate(report.started_at)} {text("by ")}
        {report.requested_by}
        {report.completed_at && (
          <>
            {text(", finished ")}
            {formatDate(report.completed_at)}
          </>
        )}
        {" · "}
        {report.lines}
        {text(" subscriptions holding access")}
      </p>
      {report.failure && (
        <p role="alert" className="text-sm text-destructive">
          {report.failure}
        </p>
      )}
      <div className={STAT_TILES_4}>
        <Tile title={text("Confirmed MRR")} value={amounts(t.confirmed_mrr)} />
        <Tile
          title={text("Unconfirmed MRR")}
          value={amounts(t.unconfirmed_mrr)}
        />
        <Tile
          title={text("Ends proposed")}
          value={String(t.ends)}
          note={`${t.shortened}${text(" access shortened")}`}
        />
        <Tile
          title={text("Would lose access at once")}
          value={String(t.access_lost_now)}
        />
      </div>
      <div className={STAT_TILES_4}>
        {t.verdicts.map((v) => (
          <Tile
            key={v.verdict}
            title={text(VERDICTS[v.verdict])}
            value={String(v.count)}
            note={v.mrr.length ? amounts(v.mrr) : undefined}
          />
        ))}
      </div>
      <div className="overflow-x-auto rounded-md border">
        <Table>
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              {["PSP", "Rail", "Subscriptions", "Read"].map((h) => (
                <TableHead key={h} className="text-muted-foreground">
                  {text(h)}
                </TableHead>
              ))}
            </TableRow>
          </TableHeader>
          <TableBody>
            {report.psps.map((p) => (
              <TableRow key={p.psp_id} data-psp={p.psp_id}>
                <TableCell>{psp(p.psp_id)}</TableCell>
                <TableCell>{p.rail}</TableCell>
                <TableCell className="tabular-nums">
                  {p.subscriptions}
                </TableCell>
                <TableCell className="text-xs [overflow-wrap:anywhere] whitespace-normal">
                  {p.unread ?? text("Read")}
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      </div>
    </section>
  )
}

function Tile({
  title,
  value,
  note,
}: {
  title: string
  value: string
  note?: string
}) {
  return (
    <Card>
      <CardHeader className="pb-1">
        <CardTitle className="text-xs font-normal text-muted-foreground uppercase">
          {title}
        </CardTitle>
      </CardHeader>
      <CardContent>
        <p className="text-2xl font-semibold tabular-nums">{value}</p>
        {note && (
          <p className="text-sm text-muted-foreground tabular-nums">{note}</p>
        )}
      </CardContent>
    </Card>
  )
}

// Lines is the report's subscriptions, filtered by the URL's verdict.
function Lines({ psp }: { psp: (id: string) => string }) {
  const { text, id: adminId } = useAdminUI()
  const { adminQueries } = useAdminServices()
  const [params, setParams] = useSearchParams()
  const filter: AccessReportLineFilter = {
    verdict: (params.get("verdict") || undefined) as Verdict | undefined,
  }
  const paging = useUrlCursor(50)
  const { data, isPending, isFetching } = useQuery(
    adminQueries.accessReportLines(
      filter,
      paging.size,
      paging.cursor || undefined
    )
  )
  return (
    <section className="flex flex-col gap-3">
      <div className="flex flex-wrap items-end justify-between gap-3">
        <h2 className="text-lg font-semibold">
          <AdminMessage id="Subscriptions" />
        </h2>
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("access-verdict")}>
            <AdminMessage id="Verdict" />
          </Label>
          <select
            id={adminId("access-verdict")}
            className={selectClass}
            value={filter.verdict ?? ""}
            onChange={(e) => {
              const next = new URLSearchParams(params)
              if (e.target.value) next.set("verdict", e.target.value)
              else next.delete("verdict")
              next.delete("cursor")
              setParams(next)
            }}
          >
            <option value="">{text("All verdicts")}</option>
            {Object.entries(VERDICTS).map(([value, label]) => (
              <option key={value} value={value}>
                {text(label)}
              </option>
            ))}
          </select>
        </div>
      </div>
      <div className="overflow-x-auto rounded-md border">
        <Table>
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              {[
                "Subscription",
                "Verdict",
                "OpenRails records",
                "The provider says",
                "Why",
                "Change",
              ].map((h) => (
                <TableHead key={h} className="text-muted-foreground">
                  {text(h)}
                </TableHead>
              ))}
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
                  <AdminMessage id="No subscription here." />
                </TableCell>
              </TableRow>
            ) : (
              data.data.map((l) => (
                <TableRow
                  key={l.subscription_id}
                  data-subscription={l.subscription_id}
                  data-verdict={l.verdict}
                >
                  <TableCell className="font-mono text-xs">
                    <Link
                      className="underline"
                      to={`/subscriptions/${l.subscription_id}`}
                    >
                      {shortId(l.subscription_id, 13)}
                    </Link>
                    <Link
                      className="block text-muted-foreground underline"
                      to={`/customers/${l.customer_id}`}
                    >
                      {shortId(l.customer_id, 13)}
                    </Link>
                    <span className="block text-muted-foreground">
                      {l.rail} · {psp(l.psp_id)}
                    </span>
                  </TableCell>
                  <TableCell className="text-xs">
                    {text(VERDICTS[l.verdict])}
                    {l.mrr && l.currency && (
                      <span className="block text-muted-foreground tabular-nums">
                        {formatNativeAmount(l.mrr, l.currency)}
                        {text(" MRR")}
                      </span>
                    )}
                  </TableCell>
                  <TableCell className="text-xs">
                    {l.recorded.status} · {l.recorded.source}
                    <span className="block">
                      {text("Access through ")}
                      {day(l.recorded.access_through)}
                    </span>
                    {l.recorded.paid_through_claim && (
                      <span className="text-held block">
                        {text("Claimed paid through ")}
                        {day(l.recorded.paid_through_claim)}
                      </span>
                    )}
                  </TableCell>
                  <TableCell className="text-xs">
                    {l.provider.source} · {l.provider.status}
                    {l.provider.object_id && (
                      <span className="block font-mono text-muted-foreground">
                        {l.provider.object_id}
                      </span>
                    )}
                    {l.provider.next_charge_at && (
                      <span className="block">
                        {text("Next charge ")}
                        {day(l.provider.next_charge_at)}
                      </span>
                    )}
                    {l.provider.paid_through && (
                      <span className="block">
                        {text("Paid through ")}
                        {day(l.provider.paid_through)}
                      </span>
                    )}
                    {l.provider.read_at && (
                      <span className="block text-muted-foreground">
                        {text("Read ")}
                        {formatDate(l.provider.read_at)}
                      </span>
                    )}
                  </TableCell>
                  <TableCell className="min-w-48 text-xs [overflow-wrap:anywhere] whitespace-normal">
                    {l.reason}
                  </TableCell>
                  <TableCell className="text-xs">
                    {l.change ? (
                      <>
                        {text(l.change === "end" ? "Ends" : "Access to")}{" "}
                        {day(l.access_ends_at)}
                        {l.proposal && (
                          <Link
                            className="block underline"
                            to="/ops/pending-actions"
                          >
                            {text("Decide in Pending actions")}
                          </Link>
                        )}
                      </>
                    ) : (
                      "—"
                    )}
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
    </section>
  )
}
