import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { STAT_TILES_4 } from "#orck/admin/lib/tile-grids"
import { useAdminServices } from "#orck/admin/context"
import * as React from "react"

import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Link, Navigate, useSearchParams } from "#orck/admin/router"

import { StatusBadge } from "#orck/admin/components/status-badge"
import { Badge } from "#orck/admin/components/ui/badge"
import { Button } from "#orck/admin/components/ui/button"
import {
  Card,
  CardContent,
  CardHeader,
  CardTitle,
} from "#orck/admin/components/ui/card"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "#orck/admin/components/ui/dialog"
import { Label } from "#orck/admin/components/ui/label"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orck/admin/components/ui/table"
import { Textarea } from "#orck/admin/components/ui/textarea"
import type { DestructiveHold, Incident } from "#orck/client/generated/wire"
import { ApiError } from "#orck/admin/lib/api/client"
import type { IncidentFilter } from "#orck/admin/lib/api/endpoints"
import { DIALOG_CONFIRM, DIALOG_FORM } from "#orck/admin/lib/dialog-width"
import { errorText } from "#orck/admin/lib/error-text"
import { formatDate } from "#orck/admin/lib/format"
import { useCursorPages } from "#orck/admin/lib/cursor-pages"
import { CursorPager } from "#orck/admin/components/cursor-pager"

import { DuplicateRecords, duplicateSubscriptions } from "./duplicate-records"
import {
  useAdminUpdates,
  useCatalogWrites,
  useMerchantConfig,
  useMerchantConfigUpdates,
  useMetrics,
  usePendingActions,
} from "#orck/admin/lib/capabilities"

// Ops lands on the incidents; one who holds only pending actions lands there.
// A notice links one incident (?incident=<id>) or a grouped type's
// (?type=<type>).
export function OpsPage() {
  const config = useMerchantConfig()
  const pending = usePendingActions()
  const [params] = useSearchParams()
  const linked = params.get("incident")
  const type = params.get("type")
  if (config)
    return (
      <IncidentsTab
        key={`${linked}:${type}`}
        linked={linked}
        type={type || undefined}
      />
    )
  return pending ? <Navigate to="/ops/pending-actions" replace /> : null
}

const severityTone: Record<string, string> = {
  critical: "bg-failed-surface text-failed",
  high: "bg-held-surface text-held",
  medium: "bg-held-surface text-held",
  low: "bg-inactive-surface text-inactive",
}

const STATES: [Incident["state"], string][] = [
  ["open", "Open"],
  ["resolved", "Resolved"],
  ["dismissed", "Dismissed"],
]

// ORPHANS is the incident of provider facts kept until their cause is fixed:
// only an item's dismissal discards one.
const ORPHANS = "orphan.unplaced"

const isProposal = (f: Incident) => f.type.startsWith("pull.")

function IncidentsTab({
  linked,
  type,
}: {
  linked: string | null
  type?: string
}) {
  const { text: adminText } = useAdminUI()
  const { adminQueries } = useAdminServices()

  const canRead = useMerchantConfig()
  const canUpdate = useMerchantConfigUpdates()
  const metrics = useMetrics()
  const [state, setState] = React.useState<Incident["state"]>("open")
  const [showSnoozed, setShowSnoozed] = React.useState(false)
  const filter: IncidentFilter = linked
    ? { ids: linked }
    : {
        state,
        type,
        include_snoozed: state === "open" && showSnoozed ? true : undefined,
      }
  const pages = useCursorPages(`${state}:${showSnoozed}`, 25)
  const {
    data,
    isPending: loading,
    isFetching,
  } = useQuery(
    adminQueries.incidents(
      filter,
      { limit: pages.size, cursor: pages.cursor },
      canRead
    )
  )
  const { data: gauges } = useQuery({
    ...adminQueries.incidentGauges(),
    enabled: metrics,
  })
  const [resolving, setResolving] = React.useState<Incident | null>(null)
  const [dismissing, setDismissing] = React.useState<Incident | null>(null)
  const [expanded, setExpanded] = React.useState<string | null>(linked)
  const rows = data?.data ?? []

  return (
    <div className="flex flex-col gap-4">
      <h1 className="text-2xl font-semibold tracking-tight">
        <AdminMessage id={"Incidents"} />
      </h1>
      <DestructiveHolds canUpdate={canUpdate} />
      {metrics && gauges && (
        <div className={STAT_TILES_4}>
          {/* Each gauge says what is wrong with the MONEY, not what the check
              is called internally: a merchant reading "freeloaders" cannot tell
              whether that costs them anything. */}
          <Gauge
            label={adminText("Open incidents")}
            value={gauges.total_open}
          />
          <Gauge
            label={adminText("Paying, no access")}
            value={gauges.orphaned_members}
            alert
          />
          <Gauge
            label={adminText("Access, not paying")}
            value={gauges.freeloaders}
            alert
          />
          <Gauge
            label={adminText("Charged twice")}
            value={gauges.duplicate_coverage}
            alert
          />
        </div>
      )}
      {linked || type ? (
        <p className="flex flex-wrap items-center gap-2 text-sm">
          {type && <span className="font-mono text-xs">{type}</span>}
          <Link className="underline" to="/ops">
            <AdminMessage id={"Show every incident"} />
          </Link>
        </p>
      ) : null}
      {!linked && (
        <div className="flex flex-wrap items-center gap-2">
          {STATES.map(([value, label]) => (
            <Button
              key={value}
              size="sm"
              variant={state === value ? "default" : "outline"}
              onClick={() => setState(value)}
            >
              {adminText(label)}
            </Button>
          ))}
          {state === "open" && (
            <Button
              size="sm"
              variant="ghost"
              onClick={() => setShowSnoozed((shown) => !shown)}
            >
              <AdminMessage
                id={showSnoozed ? "Hide snoozed" : "Show snoozed"}
              />
            </Button>
          )}
        </div>
      )}
      {loading ? (
        <p className="text-sm text-muted-foreground">
          <AdminMessage id={"Loading…"} />
        </p>
      ) : !rows.length ? (
        <p className="text-sm text-muted-foreground">
          <AdminMessage
            id={
              state === "open" && !linked
                ? "Nothing needs attention right now."
                : "No incidents."
            }
          />
        </p>
      ) : (
        <div className="overflow-x-auto rounded-md border">
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                <TableHead className="text-muted-foreground">
                  <AdminMessage id={"Severity"} />
                </TableHead>
                <TableHead className="text-muted-foreground">
                  <AdminMessage id={"Incident"} />
                </TableHead>
                <TableHead className="text-right text-muted-foreground">
                  <AdminMessage id={"Affected"} />
                </TableHead>
                <TableHead className="text-muted-foreground">
                  <AdminMessage id={"Status"} />
                </TableHead>
                <TableHead className="text-muted-foreground">
                  <AdminMessage id={"Fix"} />
                </TableHead>
                <TableHead className="text-muted-foreground">
                  <AdminMessage id={"Opened"} />
                </TableHead>
                <TableHead />
              </TableRow>
            </TableHeader>
            <TableBody>
              {rows.map((f) => (
                <React.Fragment key={f.id}>
                  <TableRow
                    data-incident={f.id}
                    className={`cursor-pointer ${f.id === linked ? "bg-primary/[0.06]" : ""}`}
                    onClick={() =>
                      setExpanded((open) => (open === f.id ? null : f.id))
                    }
                  >
                    <TableCell>
                      <Badge
                        variant="secondary"
                        className={severityTone[f.severity] ?? ""}
                      >
                        {f.severity}
                      </Badge>
                    </TableCell>
                    <TableCell className="min-w-48 whitespace-normal">
                      <p className="text-sm font-medium">{f.label}</p>
                      <p className="text-xs [overflow-wrap:anywhere] text-muted-foreground">
                        {f.type}
                        {f.subject ? ` · ${f.subject}` : ""}
                      </p>
                    </TableCell>
                    <TableCell className="text-right tabular-nums">
                      {f.open_items}
                      {f.items_dropped > 0 && (
                        <span className="block text-xs text-muted-foreground">
                          +{f.items_dropped} <AdminMessage id={"not kept"} />
                        </span>
                      )}
                    </TableCell>
                    <TableCell>
                      <div className="flex flex-wrap gap-1">
                        <StatusBadge status={f.state} />
                        {f.state === "open" && !f.needs_person && (
                          <Badge variant="secondary">
                            <AdminMessage id={"Repairing"} />
                          </Badge>
                        )}
                        {f.episode > 1 && (
                          <Badge variant="secondary">
                            <AdminMessage id={"Episode "} />
                            {f.episode}
                          </Badge>
                        )}
                        {f.acknowledged_at && (
                          <Badge variant="secondary">
                            <AdminMessage id={"Acknowledged"} />
                          </Badge>
                        )}
                        {f.snoozed_until && (
                          <Badge variant="secondary">
                            <AdminMessage id={"Snoozed until "} />
                            {formatDate(f.snoozed_until)}
                          </Badge>
                        )}
                      </div>
                    </TableCell>
                    <TableCell className="min-w-40 [overflow-wrap:anywhere] whitespace-normal">
                      {f.fix}
                    </TableCell>
                    <TableCell className="min-w-24 whitespace-normal">
                      {formatDate(f.opened_at)}
                    </TableCell>
                    <TableCell
                      className="text-right"
                      onClick={(event) => event.stopPropagation()}
                    >
                      <IncidentActions
                        incident={f}
                        canUpdate={canUpdate}
                        onResolve={() => setResolving(f)}
                        onDismiss={() => setDismissing(f)}
                        onReview={() => setExpanded(f.id)}
                      />
                    </TableCell>
                  </TableRow>
                  {expanded === f.id && (
                    <TableRow className="hover:bg-transparent">
                      <TableCell colSpan={7}>
                        {duplicateSubscriptions(f) ? (
                          <DuplicateRecords
                            incident={f}
                            canUpdate={canUpdate}
                          />
                        ) : (
                          <IncidentDetail incident={f} canUpdate={canUpdate} />
                        )}
                      </TableCell>
                    </TableRow>
                  )}
                </React.Fragment>
              ))}
            </TableBody>
          </Table>
        </div>
      )}
      {!linked && (
        <CursorPager
          pages={pages}
          rows={rows.length}
          nextCursor={data?.next_cursor}
          busy={isFetching}
        />
      )}
      {resolving && (
        <ResolveIncidentDialog
          incident={resolving}
          onClose={() => setResolving(null)}
        />
      )}
      {dismissing && (
        <DismissIncidentDialog
          incident={dismissing}
          onClose={() => setDismissing(null)}
        />
      )}
    </div>
  )
}

// IncidentDetail is what OpenRails saw and the open records an incident is
// about. A kept provider fact is discarded here, one at a time, with why.
function IncidentDetail({
  incident,
  canUpdate,
}: {
  incident: Incident
  canUpdate: boolean
}) {
  const { adminQueries } = useAdminServices()
  const pages = useCursorPages(incident.id, 25)
  const { data, isPending, isFetching } = useQuery(
    adminQueries.incidentItems(incident.id, {
      limit: pages.size,
      cursor: pages.cursor,
    })
  )
  const [dismissing, setDismissing] = React.useState<string | null>(null)
  const dismissible =
    canUpdate && incident.type === ORPHANS && incident.state === "open"
  const rows = data?.data ?? []
  return (
    <div className="flex flex-col gap-2" data-testid="incident-items">
      {incident.action && (
        <p className="text-sm [overflow-wrap:anywhere] whitespace-normal">
          {incident.action}
        </p>
      )}
      <p className="text-xs font-medium text-muted-foreground uppercase">
        <AdminMessage id={"Affected records"} />
      </p>
      {isPending ? (
        <p className="text-sm text-muted-foreground">
          <AdminMessage id={"Loading…"} />
        </p>
      ) : !rows.length ? (
        <p className="text-sm text-muted-foreground">
          <AdminMessage id={"No open records."} />
        </p>
      ) : (
        <ul className="grid gap-1 text-xs">
          {rows.map((item) => (
            <li
              key={item.key}
              data-item={item.key}
              className="flex flex-wrap items-center justify-between gap-2"
            >
              <span className="[overflow-wrap:anywhere]">{item.key}</span>
              <span className="flex items-center gap-2 text-muted-foreground">
                {formatDate(item.last_seen_at)}
                {dismissible && (
                  <Button
                    variant="ghost"
                    size="sm"
                    onClick={() => setDismissing(item.key)}
                  >
                    <AdminMessage id={"Dismiss"} />
                  </Button>
                )}
              </span>
            </li>
          ))}
        </ul>
      )}
      <CursorPager
        pages={pages}
        rows={rows.length}
        nextCursor={data?.next_cursor}
        busy={isFetching}
      />
      {dismissing && (
        <DismissIncidentDialog
          incident={incident}
          item={dismissing}
          onClose={() => setDismissing(null)}
        />
      )}
    </div>
  )
}

// IncidentActions is what a person does with an incident. Each open one is
// acknowledged or snoozed. A pull's proposal is approved or dismissed in the
// inbox, never here; kept provider facts are reviewed, and an unmapped
// provider price mapped in the catalog: fixing their cause places them, and
// only an item is dismissed; a duplicate subscription is decided item by
// item; a breaker's trip clears with its hold. Any other is dismissed with
// why or resolved.
function IncidentActions({
  incident: f,
  canUpdate,
  onResolve,
  onDismiss,
  onReview,
}: {
  incident: Incident
  canUpdate: boolean
  onResolve: () => void
  onDismiss: () => void
  onReview: () => void
}) {
  const { text } = useAdminUI()
  const { adminMutations, toast, toastApiError } = useAdminServices()
  const queryClient = useQueryClient()
  const catalogWrites = useCatalogWrites()
  const acknowledge = useMutation(
    adminMutations.acknowledgeIncident(queryClient)
  )
  const snooze = useMutation(adminMutations.snoozeIncident(queryClient))
  const busy = acknowledge.isPending || snooze.isPending
  if (f.state === "resolved") return null
  const open = f.state === "open"

  const act = async (
    run: () => Promise<unknown>,
    done: string,
    failed: string
  ) => {
    try {
      await run()
      toast.success(text(done))
    } catch (err) {
      toastApiError(err, text(failed))
    }
  }
  const snoozeFor = (until: string | null) =>
    act(
      () => snooze.mutateAsync({ id: f.id, until }),
      until ? "Snoozed for a day" : "Woken",
      "Snooze"
    )

  const decide = () => {
    if (isProposal(f))
      return (
        <Link
          className="text-sm underline"
          to={`/ops/pending-actions?proposals=${encodeURIComponent(f.id)}`}
        >
          <AdminMessage id={"Review"} />
        </Link>
      )
    if (f.type === ORPHANS)
      return (
        <>
          {catalogWrites && f.subject.startsWith(UNMAPPED_PRICE) && (
            <Link
              className="text-sm underline"
              to={`/catalog?${new URLSearchParams({
                map: subjectRef(f.subject),
                ...(f.psp_id ? { psp: f.psp_id } : {}),
              })}`}
            >
              <AdminMessage id={"Map in catalog"} />
            </Link>
          )}
          <Button variant="outline" size="sm" onClick={onReview}>
            <AdminMessage id={"Review"} />
          </Button>
        </>
      )
    if (duplicateSubscriptions(f))
      return (
        <Button variant="outline" size="sm" onClick={onReview}>
          <AdminMessage id={"Review"} />
        </Button>
      )
    if (f.type === "hold.breaker")
      return (
        <span className="text-xs text-muted-foreground">
          <AdminMessage id={"Clears with its hold"} />
        </span>
      )
    if (!canUpdate) return null
    return (
      <>
        {open && (
          <Button variant="ghost" size="sm" onClick={onDismiss}>
            <AdminMessage id={"Dismiss"} />
          </Button>
        )}
        <Button variant="outline" size="sm" onClick={onResolve}>
          <AdminMessage id={"Resolve"} />
        </Button>
      </>
    )
  }

  // Stacked, so a 1230px column shows the last one.
  return (
    <div className="flex flex-col items-end gap-1">
      {canUpdate && open && !f.acknowledged_at && (
        <Button
          variant="ghost"
          size="sm"
          disabled={busy}
          onClick={() =>
            act(
              () => acknowledge.mutateAsync(f.id),
              "Acknowledged",
              "Acknowledge"
            )
          }
        >
          <AdminMessage id={"Acknowledge"} />
        </Button>
      )}
      {canUpdate && open && (
        <Button
          variant="ghost"
          size="sm"
          disabled={busy}
          onClick={() =>
            snoozeFor(
              f.snoozed_until
                ? null
                : new Date(Date.now() + 24 * 60 * 60 * 1000).toISOString()
            )
          }
        >
          <AdminMessage id={f.snoozed_until ? "Wake" : "Snooze a day"} />
        </Button>
      )}
      {decide()}
    </div>
  )
}

// UNMAPPED_PRICE begins the subject of the orphans an unmapped provider
// price keeps: price.unmapped:<psp>:<ref>.
const UNMAPPED_PRICE = "price.unmapped:"

// subjectRef is the provider reference an unmapped price's subject names.
function subjectRef(subject: string): string {
  return subject.split(":").slice(2).join(":")
}

function Gauge({
  label,
  value,
  alert,
}: {
  label: string
  value: number
  alert?: boolean
}) {
  return (
    <Card>
      <CardHeader className="pb-1">
        <CardTitle className="text-xs font-normal text-muted-foreground uppercase">
          {label}
        </CardTitle>
      </CardHeader>
      <CardContent>
        <p
          className={`text-2xl font-semibold ${alert && value > 0 ? "text-failed" : ""}`}
        >
          {value}
        </p>
      </CardContent>
    </Card>
  )
}

// DismissIncidentDialog accepts an incident with why: it is told no more and
// resolves when its items clear. With item it dismisses that one record,
// never raised again.
function DismissIncidentDialog({
  incident,
  item,
  onClose,
}: {
  incident: Incident
  item?: string
  onClose: () => void
}) {
  const { text, id: adminId } = useAdminUI()
  const { adminMutations, toast, toastApiError } = useAdminServices()
  const queryClient = useQueryClient()
  const dismissal = useMutation(adminMutations.dismissIncident(queryClient))
  const [reason, setReason] = React.useState("")
  const trimmed = reason.trim()
  const title = item ? "Dismiss record" : "Dismiss incident"
  return (
    <Dialog open onOpenChange={(o) => !o && !dismissal.isPending && onClose()}>
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>
            <AdminMessage id={title} />
          </DialogTitle>
          <DialogDescription>
            {item ?? incident.label} ·{" "}
            <AdminMessage
              id={
                item
                  ? "it clears and is never raised again."
                  : "it is told no more, and resolves when its records clear."
              }
            />
          </DialogDescription>
        </DialogHeader>
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("dismiss-reason")}>
            <AdminMessage id="Reason (required)" />
          </Label>
          <Textarea
            id={adminId("dismiss-reason")}
            value={reason}
            maxLength={2000}
            onChange={(e) => setReason(e.target.value)}
          />
        </div>
        <DialogFooter>
          <Button
            variant="outline"
            disabled={dismissal.isPending}
            onClick={onClose}
          >
            <AdminMessage id="Cancel" />
          </Button>
          <Button
            disabled={!trimmed || dismissal.isPending}
            onClick={async () => {
              try {
                await dismissal.mutateAsync({
                  id: incident.id,
                  reason: trimmed,
                  item,
                })
                toast.success(
                  text(item ? "Record dismissed" : "Incident dismissed")
                )
                onClose()
              } catch (err) {
                toastApiError(err, text(title))
              }
            }}
          >
            <AdminMessage id="Dismiss" />
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

function ResolveIncidentDialog({
  incident,
  onClose,
}: {
  incident: Incident
  onClose: () => void
}) {
  const { toast, toastApiError, adminMutations } = useAdminServices()

  const { id: adminId, text } = useAdminUI()

  const queryClient = useQueryClient()
  const resolution = useMutation(adminMutations.resolveIncident(queryClient))
  const [reason, setReason] = React.useState("")
  // Every recommendation but a plain resume revokes, grants, cancels or
  // refunds, which also needs customer support's manage.
  const customerWrites = useAdminUpdates()
  const canApprove =
    Boolean(incident.recommendation) &&
    (incident.recommendation?.action === "ack_resume" || customerWrites)

  const resolve = async (approve: boolean) => {
    try {
      await resolution.mutateAsync({
        id: incident.id,
        reason: reason.trim() || undefined,
        approve: approve || undefined,
      })
      toast.success(
        text(approve ? "Recommendation executed" : "Incident resolved")
      )
      onClose()
    } catch (err) {
      toastApiError(err, text("Resolve incident"))
    }
  }

  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>
            <AdminMessage id={"Resolve incident"} />
          </DialogTitle>
          <DialogDescription>
            {incident.label} · {incident.open_items}{" "}
            <AdminMessage id={"affected"} />
          </DialogDescription>
        </DialogHeader>
        {incident.recommendation ? (
          <div className="rounded-md bg-muted p-3 text-sm">
            <p className="font-medium">
              <AdminMessage id={"Recommended: "} />
              {incident.recommendation.action}
            </p>
            {incident.recommendation.params && (
              <pre className="mt-1 overflow-auto text-xs">
                {JSON.stringify(incident.recommendation.params, null, 2)}
              </pre>
            )}
          </div>
        ) : (
          <p className="text-sm text-muted-foreground">
            <AdminMessage
              id={
                "Mark it resolved once you have handled its cause. If OpenRails sees it again, it opens anew and is told again."
              }
            />
          </p>
        )}
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("resolve-reason")}>
            <AdminMessage id={"Reason"} />
          </Label>
          <Textarea
            id={adminId("resolve-reason")}
            value={reason}
            maxLength={2000}
            onChange={(event) => setReason(event.target.value)}
          />
        </div>
        <DialogFooter>
          <Button
            variant="outline"
            disabled={resolution.isPending}
            onClick={onClose}
          >
            <AdminMessage id={"Cancel"} />
          </Button>
          <Button
            variant="outline"
            disabled={resolution.isPending}
            onClick={() => resolve(false)}
          >
            <AdminMessage id={"Mark resolved"} />
          </Button>
          {canApprove && (
            <Button
              disabled={resolution.isPending}
              onClick={() => resolve(true)}
            >
              {text(
                resolution.isPending ? "Working…" : "Approve recommendation"
              )}
            </Button>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

// DestructiveHolds lists the open holds: the destructive-action limit's on
// refunds, revokes and cancels, the deployment's wherever it tripped, each
// with when it ends by itself, a day after the trip; and the erasure hold on
// the directory's contact erasures, which waits for a person. Someone other
// than the one a hold stopped clears it.
function DestructiveHolds({ canUpdate }: { canUpdate: boolean }) {
  const { text: adminText } = useAdminUI()
  const { adminQueries } = useAdminServices()
  const { data } = useQuery(adminQueries.destructiveHolds())
  const [clearing, setClearing] = React.useState<DestructiveHold | null>(null)
  const open = data?.data.filter((hold) => !hold.cleared_at) ?? []
  if (!open.length) return null
  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-sm">
          <AdminMessage id={"Holds"} />
        </CardTitle>
      </CardHeader>
      <CardContent className="grid gap-3">
        {open.map((hold) => (
          <div
            key={hold.id}
            className="flex flex-wrap items-center justify-between gap-3"
            data-hold-scope={hold.scope}
          >
            <div className="min-w-0 text-sm">
              {hold.scope === "erasure" ? (
                <p>
                  {adminText("Contact erasures reached the limit of")}{" "}
                  {hold.ceiling}{" "}
                  {adminText(
                    hold.window === "hour" ? "in an hour." : "in a day."
                  )}{" "}
                  {adminText("The rest wait until someone clears the hold.")}
                </p>
              ) : (
                <p>
                  {adminText(
                    hold.scope === "deployment"
                      ? "All merchants together reached the deployment's limit of"
                      : hold.scope === "actor"
                        ? "A staff member reached the limit of"
                        : "Staff reached the limit of"
                  )}{" "}
                  {hold.ceiling}{" "}
                  {adminText(
                    hold.window === "hour"
                      ? "refunds, revokes or cancels in an hour."
                      : "refunds, revokes or cancels in a day."
                  )}{" "}
                  {adminText(
                    hold.scope === "deployment"
                      ? "They are paused at every merchant"
                      : "These are paused"
                  )}{" "}
                  {hold.ends_at ? (
                    <>
                      {adminText("until about")}{" "}
                      <time dateTime={hold.ends_at} data-testid="hold-ends-at">
                        {formatDate(hold.ends_at)}
                      </time>
                      {adminText(", or until someone clears the hold.")}
                    </>
                  ) : (
                    adminText("until someone clears the hold.")
                  )}
                </p>
              )}
              <p className="text-xs text-muted-foreground">
                <AdminMessage id={"Held since"} /> {formatDate(hold.opened_at)}
              </p>
            </div>
            {/* Every hold clears through the hold route, which also takes
                the root unlock; an erasure hold needs customer support's
                manage beside configuration's, on either route. */}
            {canUpdate && (
              <Button variant="outline" onClick={() => setClearing(hold)}>
                <AdminMessage id={"Clear hold"} />
              </Button>
            )}
          </div>
        ))}
      </CardContent>
      {clearing && (
        <ClearHoldDialog hold={clearing} onClose={() => setClearing(null)} />
      )}
    </Card>
  )
}

// clearRefusal says why a clear was refused. The server answers 403 both to
// the person the hold stopped and to one without the unlock permission; only
// its message tells them apart.
function clearRefusal(error: unknown, hold: DestructiveHold): string {
  if (error instanceof ApiError) {
    if (error.status === 403)
      return /trigger/i.test(error.message)
        ? "A different person must clear this hold."
        : hold.scope === "erasure"
          ? "Clearing a contact-erasure hold also needs permission to manage customers."
          : "You don't have permission to clear holds."
    if (error.code === "authorization_unavailable")
      return "Billing couldn't check your permission to clear holds. Try again in a moment."
    if (error.status === 404 || error.code === "resource_conflict")
      return "This hold was already cleared or no longer exists."
  }
  return errorText(error).text
}

function ClearHoldDialog({
  hold,
  onClose,
}: {
  hold: DestructiveHold
  onClose: () => void
}) {
  const { toast, adminMutations } = useAdminServices()
  const { id: adminId, text: adminText } = useAdminUI()
  const queryClient = useQueryClient()
  const clear = useMutation(adminMutations.clearDestructiveHold(queryClient))
  const [reason, setReason] = React.useState("")
  const trimmed = reason.trim()
  return (
    <Dialog open onOpenChange={(o) => !o && !clear.isPending && onClose()}>
      <DialogContent className={DIALOG_CONFIRM}>
        <DialogHeader>
          <DialogTitle>
            <AdminMessage id={"Clear this hold?"} />
          </DialogTitle>
          <DialogDescription>
            <AdminMessage
              id={
                hold.scope === "erasure"
                  ? "The waiting contact erasures run: each permanently deletes its customer's contact, message log and notification history. Clearing it needs permission to manage both the configuration and customers."
                  : "Refunds, revokes and cancels start working again for the people it held. Someone other than the person it stopped must clear it."
              }
            />
          </DialogDescription>
        </DialogHeader>
        <form
          id={adminId("clear-hold")}
          className="grid gap-1.5"
          onSubmit={async (event) => {
            event.preventDefault()
            if (!trimmed) return
            // Awaited, not a mutate callback: the refreshed list drops the
            // hold and this dialog with it before such a callback would run.
            try {
              await clear.mutateAsync({ id: hold.id, reason: trimmed })
            } catch {
              return // shown from clear.error
            }
            toast.success(adminText("Hold cleared"))
            onClose()
          }}
        >
          <Label htmlFor={adminId("clear-hold-reason")}>
            <AdminMessage id={"Reason (required)"} />
          </Label>
          <Textarea
            id={adminId("clear-hold-reason")}
            value={reason}
            maxLength={2000}
            onChange={(event) => setReason(event.target.value)}
          />
        </form>
        {clear.error && (
          <p role="alert" className="text-sm text-destructive">
            {adminText(clearRefusal(clear.error, hold))}
          </p>
        )}
        <DialogFooter>
          <Button
            variant="outline"
            disabled={clear.isPending}
            onClick={onClose}
          >
            <AdminMessage id={"Cancel"} />
          </Button>
          <Button
            type="submit"
            form={adminId("clear-hold")}
            disabled={!trimmed || clear.isPending}
          >
            {adminText(clear.isPending ? "Clearing…" : "Clear hold")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
