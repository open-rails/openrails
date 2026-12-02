import { AdminMessage, useAdminUI } from "#orck/admin/ui-context"
import { STAT_TILES_4 } from "#orck/admin/lib/tile-grids"
import { useAdminServices } from "#orck/admin/context"
import * as React from "react"

import { useForm } from "@tanstack/react-form"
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
import type { DestructiveHold, Finding } from "#orck/client/generated/wire"
import { ApiError } from "#orck/admin/lib/api/client"
import { DIALOG_CONFIRM, DIALOG_FORM } from "#orck/admin/lib/dialog-width"
import { errorText } from "#orck/admin/lib/error-text"
import { formatDate } from "#orck/admin/lib/format"
import { useCursorPages } from "#orck/admin/lib/cursor-pages"
import { CursorPager } from "#orck/admin/components/cursor-pager"

import { DUPLICATE_SUBSCRIPTION, DuplicateRecords } from "./duplicate-records"
import {
  useAdminUpdates,
  useCatalogWrites,
  useMerchantConfig,
  useMerchantConfigUpdates,
  useMetrics,
  usePendingActions,
} from "#orck/admin/lib/capabilities"

// Ops lands on the findings; one who holds only pending actions lands there.
export function OpsPage() {
  const config = useMerchantConfig()
  const pending = usePendingActions()
  if (config) return <FindingsTab />
  return pending ? <Navigate to="/ops/pending-actions" replace /> : null
}

const severityTone: Record<string, string> = {
  critical: "bg-failed-surface text-failed",
  high: "bg-held-surface text-held",
  medium: "bg-held-surface text-held",
  low: "bg-inactive-surface text-inactive",
}

function FindingsTab() {
  const { text: adminText } = useAdminUI()
  const { adminQueries, adminMutations, toast, toastApiError } =
    useAdminServices()
  const queryClient = useQueryClient()

  const canRead = useMerchantConfig()
  const canUpdate = useMerchantConfigUpdates()
  const metrics = useMetrics()
  const [view, setView] = React.useState<"issue" | "info">("issue")
  const [showSnoozed, setShowSnoozed] = React.useState(false)
  const pages = useCursorPages(`${view}:${showSnoozed}`, 25)
  const { data, isPending: loading, isFetching } = useQuery(
    adminQueries.findings(
      { class: view, include_snoozed: showSnoozed },
      { limit: pages.size, cursor: pages.cursor },
      canRead
    )
  )
  const { data: gauges } = useQuery({
    ...adminQueries.findingSummary(),
    enabled: metrics,
  })
  const [resolving, setResolving] = React.useState<Finding | null>(null)
  const [selected, setSelected] = React.useState<string[]>([])
  // The bell and alert emails link one finding: ?finding=<id>.
  const [params] = useSearchParams()
  const linked = params.get("finding")
  const [expanded, setExpanded] = React.useState<string | null>(linked)
  const acknowledge = useMutation(
    adminMutations.acknowledgeFindings(queryClient)
  )
  const snooze = useMutation(adminMutations.snoozeFindings(queryClient))
  const busy = acknowledge.isPending || snooze.isPending
  const rows = data?.data ?? []

  const act = async (
    run: () => Promise<unknown>,
    done: string,
    failed: string
  ) => {
    try {
      await run()
      toast.success(done)
      setSelected([])
    } catch (err) {
      toastApiError(err, failed)
    }
  }
  const acknowledgeAll = (ids: string[]) =>
    act(() => acknowledge.mutateAsync(ids), "Acknowledged", "Acknowledge")
  const snoozeDay = (ids: string[]) =>
    act(
      () =>
        snooze.mutateAsync({
          ids,
          until: new Date(Date.now() + 24 * 60 * 60 * 1000).toISOString(),
        }),
      "Snoozed for a day",
      "Snooze"
    )
  const toggle = (id: string) =>
    setSelected((ids) =>
      ids.includes(id) ? ids.filter((x) => x !== id) : [...ids, id]
    )

  return (
    <div className="flex flex-col gap-4">
      <h1 className="text-2xl font-semibold tracking-tight">
        <AdminMessage id={"Issues"} />
      </h1>
      <DestructiveHolds canUpdate={canUpdate} />
      {metrics && gauges && (
        <div className={STAT_TILES_4}>
          {/* Each gauge says what is wrong with the MONEY, not what the check
              is called internally: a merchant reading "freeloaders" cannot tell
              whether that costs them anything. */}
          <Gauge label={adminText("Open issues")} value={gauges.total_open} />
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
      <div className="flex flex-wrap items-center gap-2">
        <Button
          size="sm"
          variant={view === "issue" ? "default" : "outline"}
          onClick={() => setView("issue")}
        >
          <AdminMessage id={"Needs attention"} />
        </Button>
        <Button
          size="sm"
          variant={view === "info" ? "default" : "outline"}
          onClick={() => setView("info")}
        >
          <AdminMessage id={"Informational"} />
        </Button>
        <Button
          size="sm"
          variant="ghost"
          onClick={() => setShowSnoozed((shown) => !shown)}
        >
          <AdminMessage id={showSnoozed ? "Hide snoozed" : "Show snoozed"} />
        </Button>
        {canUpdate && selected.length > 0 && (
          <>
            <Button
              size="sm"
              variant="outline"
              disabled={busy}
              onClick={() => acknowledgeAll(selected)}
            >
              <AdminMessage id={"Acknowledge selected"} /> ({selected.length})
            </Button>
            <Button
              size="sm"
              variant="outline"
              disabled={busy}
              onClick={() => snoozeDay(selected)}
            >
              <AdminMessage id={"Snooze selected for a day"} />
            </Button>
          </>
        )}
      </div>
      {loading ? (
        <p className="text-sm text-muted-foreground">
          <AdminMessage id={"Loading…"} />
        </p>
      ) : !rows.length ? (
        <p className="text-sm text-muted-foreground">
          <AdminMessage id={"Nothing needs attention right now."} />
        </p>
      ) : (
        <div className="overflow-x-auto rounded-md border">
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                {canUpdate && <TableHead />}
                <TableHead className="text-muted-foreground">
                  <AdminMessage id={"Severity"} />
                </TableHead>
                <TableHead className="text-muted-foreground">
                  <AdminMessage id={"Issue"} />
                </TableHead>
                <TableHead className="text-right text-muted-foreground">
                  <AdminMessage id={"Affected"} />
                </TableHead>
                <TableHead className="text-muted-foreground">
                  <AdminMessage id={"Status"} />
                </TableHead>
                <TableHead className="text-muted-foreground">
                  <AdminMessage id={"Recommendation"} />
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
                    className={`cursor-pointer ${f.id === linked ? "bg-primary/[0.06]" : ""}`}
                    onClick={() =>
                      setExpanded((open) => (open === f.id ? null : f.id))
                    }
                  >
                    {canUpdate && (
                      <TableCell onClick={(event) => event.stopPropagation()}>
                        <input
                          type="checkbox"
                          aria-label={adminText("Select")}
                          checked={selected.includes(f.id)}
                          onChange={() => toggle(f.id)}
                        />
                      </TableCell>
                    )}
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
                        {f.finding_type}
                        {f.cause_key ? ` · ${f.cause_key}` : ""}
                      </p>
                    </TableCell>
                    <TableCell className="text-right tabular-nums">
                      {f.subject_count}
                    </TableCell>
                    <TableCell>
                      <div className="flex flex-wrap gap-1">
                        <StatusBadge status={f.status} />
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
                      {f.recommendation?.action ?? f.recommended_action ?? "—"}
                    </TableCell>
                    <TableCell className="min-w-24 whitespace-normal">
                      {formatDate(f.opened_at)}
                    </TableCell>
                    <TableCell
                      className="text-right"
                      onClick={(event) => event.stopPropagation()}
                    >
                      {/* Stacked, so a 1230px column shows the last one. */}
                      <div className="flex flex-col items-end gap-1">
                        {canUpdate && !f.resolved_at && !f.acknowledged_at && (
                          <Button
                            variant="ghost"
                            size="sm"
                            disabled={busy}
                            onClick={() => acknowledgeAll([f.id])}
                          >
                            <AdminMessage id={"Acknowledge"} />
                          </Button>
                        )}
                        <FindingAction
                          finding={f}
                          canUpdate={canUpdate}
                          onResolve={() => setResolving(f)}
                          onReview={() => setExpanded(f.id)}
                        />
                      </div>
                    </TableCell>
                  </TableRow>
                  {expanded === f.id && (
                    <TableRow className="hover:bg-transparent">
                      <TableCell colSpan={canUpdate ? 8 : 7}>
                        {f.finding_type === DUPLICATE_SUBSCRIPTION ? (
                          <DuplicateRecords finding={f} canUpdate={canUpdate} />
                        ) : f.finding_type === "catalog.price.unmapped" &&
                          f.psp_id ? (
                          <ParkedOnPlan finding={f} psp={f.psp_id} />
                        ) : (
                          <AffectedRecords finding={f} />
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
      <CursorPager
        pages={pages}
        rows={rows.length}
        nextCursor={data?.next_cursor}
        busy={isFetching}
      />
      {resolving && (
        <ResolveFindingDialog
          finding={resolving}
          onClose={() => setResolving(null)}
        />
      )}
    </div>
  )
}

// ParkedOnPlan pages the subscriptions an unmapped provider plan parks: they
// land once it is mapped to a product.
function ParkedOnPlan({ finding, psp }: { finding: Finding; psp: string }) {
  const { importQueries } = useAdminServices()
  const pages = useCursorPages(finding.id, 25)
  const { data, isPending, isFetching } = useQuery(
    importQueries.parked(
      { psp, price_ref: finding.cause_key },
      pages.size,
      pages.cursor || undefined
    )
  )
  const rows = data?.data ?? []
  if (isPending)
    return (
      <p className="text-sm text-muted-foreground">
        <AdminMessage id={"Loading…"} />
      </p>
    )
  return (
    <div className="flex flex-col gap-2" data-testid="parked-on-plan">
      <p className="text-xs font-medium text-muted-foreground uppercase">
        <AdminMessage id={"Subscriptions waiting for this plan"} />
      </p>
      {!rows.length ? (
        <p className="text-sm text-muted-foreground">
          <AdminMessage id={"None waiting."} />
        </p>
      ) : (
        <ul className="grid gap-1 text-xs">
          {rows.map((park) => (
            <li
              key={park.id}
              data-ref={park.subscription_ref}
              className="flex flex-wrap justify-between gap-2"
            >
              <span className="[overflow-wrap:anywhere]">
                {park.subscription_ref}
                {park.customer_ref ? ` · ${park.customer_ref}` : ""}
              </span>
              <span className="text-muted-foreground">
                <AdminMessage id={"Waiting since "} />
                {formatDate(park.parked_at)}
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
    </div>
  )
}

// AffectedRecords pages the records one finding's cause affects.
function AffectedRecords({ finding }: { finding: Finding }) {
  const { adminQueries } = useAdminServices()
  const pages = useCursorPages(finding.id, 25)
  const { data, isPending, isFetching } = useQuery(
    adminQueries.findingSubjects(finding.id, {
      limit: pages.size,
      cursor: pages.cursor,
    })
  )
  const rows = data?.data ?? []
  if (isPending)
    return (
      <p className="text-sm text-muted-foreground">
        <AdminMessage id={"Loading…"} />
      </p>
    )
  return (
    <div className="flex flex-col gap-2">
      <p className="text-xs font-medium text-muted-foreground uppercase">
        <AdminMessage id={"Affected records"} />
      </p>
      {!rows.length ? (
        <p className="text-sm text-muted-foreground">
          <AdminMessage id={"No open records."} />
        </p>
      ) : (
        <ul className="grid gap-1 text-xs">
          {rows.map((record) => (
            <li
              key={record.subject_key}
              className="flex flex-wrap justify-between gap-2"
            >
              <span className="[overflow-wrap:anywhere]">
                {record.subject_key}
              </span>
              <span className="text-muted-foreground">
                {formatDate(record.last_seen_at)}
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
    </div>
  )
}

// FindingAction is what a person does with an open finding. A pull's
// proposal is approved or dismissed in the inbox, never resolved here; an
// unmapped provider price is mapped to a product in the catalog, or
// dismissed here as not the merchant's; a duplicate subscription is decided
// record by record.
function FindingAction({
  finding: f,
  canUpdate,
  onResolve,
  onReview,
}: {
  finding: Finding
  canUpdate: boolean
  onResolve: () => void
  onReview: () => void
}) {
  const catalogWrites = useCatalogWrites()
  if (f.resolved_at) return null
  if (f.finding_type === DUPLICATE_SUBSCRIPTION)
    return (
      <Button variant="outline" size="sm" onClick={onReview}>
        <AdminMessage id={"Review"} />
      </Button>
    )
  if (f.finding_type.startsWith("pull."))
    return (
      <Link
        className="text-sm underline"
        to={`/ops/pending-actions?proposals=${encodeURIComponent(f.id)}`}
      >
        <AdminMessage id={"Review"} />
      </Link>
    )
  if (f.finding_type === "catalog.price.unmapped")
    return (
      <span className="inline-flex items-center gap-2">
        {catalogWrites && (
          <Link
            className="text-sm underline"
            to={`/catalog?${new URLSearchParams({
              map: f.cause_key,
              ...(f.psp_id ? { psp: f.psp_id } : {}),
            })}`}
          >
            <AdminMessage id={"Map in catalog"} />
          </Link>
        )}
        {canUpdate && <DismissPriceButton finding={f} />}
      </span>
    )
  if (!canUpdate) return null
  return (
    <Button variant="outline" size="sm" onClick={onResolve}>
      <AdminMessage id={"Resolve"} />
    </Button>
  )
}

// DismissPriceButton ignores an unmapped price's finding: the price is not
// the merchant's to sell. Its parked subscriptions stay parked.
function DismissPriceButton({ finding }: { finding: Finding }) {
  const { text, id: adminId } = useAdminUI()
  const { importMutations, toast, toastApiError } = useAdminServices()
  const queryClient = useQueryClient()
  const dismiss = useMutation(importMutations.dismissPrice(queryClient))
  const [open, setOpen] = React.useState(false)
  const [notes, setNotes] = React.useState("")
  return (
    <>
      <Button variant="ghost" size="sm" onClick={() => setOpen(true)}>
        <AdminMessage id="Dismiss" />
      </Button>
      {open && (
        <Dialog open onOpenChange={(next) => !next && setOpen(false)}>
          <DialogContent className={DIALOG_FORM}>
            <DialogHeader>
              <DialogTitle>
                <AdminMessage id="Dismiss provider price" />
              </DialogTitle>
              <DialogDescription>
                {finding.subject_key} ·{" "}
                <AdminMessage id="its finding is ignored; subscriptions on it stay parked." />
              </DialogDescription>
            </DialogHeader>
            <div className="grid gap-1.5">
              <Label htmlFor={adminId("dismiss-notes")}>
                <AdminMessage id="Notes (required)" />
              </Label>
              <Textarea
                id={adminId("dismiss-notes")}
                value={notes}
                onChange={(e) => setNotes(e.target.value)}
              />
            </div>
            <DialogFooter>
              <Button variant="outline" onClick={() => setOpen(false)}>
                <AdminMessage id="Cancel" />
              </Button>
              <Button
                disabled={!notes.trim() || dismiss.isPending}
                onClick={async () => {
                  try {
                    await dismiss.mutateAsync({
                      finding: finding.id,
                      notes: notes.trim(),
                    })
                    toast.success(text("Price dismissed"))
                    setOpen(false)
                  } catch (err) {
                    toastApiError(err, text("Dismiss provider price"))
                  }
                }}
              >
                <AdminMessage id="Dismiss" />
              </Button>
            </DialogFooter>
          </DialogContent>
        </Dialog>
      )}
    </>
  )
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

function ResolveFindingDialog({
  finding,
  onClose,
}: {
  finding: Finding
  onClose: () => void
}) {
  const { toast, toastApiError, adminMutations } = useAdminServices()

  const { id: adminId } = useAdminUI()

  const queryClient = useQueryClient()
  const resolution = useMutation(adminMutations.resolveFinding(queryClient))
  const form = useForm({ defaultValues: { notes: "" } })
  // Every recommendation but a plain resume revokes, grants, cancels or
  // refunds, which also needs customer support's manage.
  const customerWrites = useAdminUpdates()
  const canApprove =
    Boolean(finding.recommendation) &&
    (finding.recommendation?.action === "ack_resume" || customerWrites)

  const resolve = async (outcome: "approve" | "resolve") => {
    try {
      await resolution.mutateAsync({
        id: finding.id,
        outcome,
        notes: form.state.values.notes,
      })
      toast.success(
        outcome === "approve" ? "Recommendation executed" : "Issue resolved"
      )
      onClose()
    } catch (err) {
      toastApiError(err, "Resolve finding")
    }
  }

  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>
            <AdminMessage id={"Resolve finding"} />
          </DialogTitle>
          <DialogDescription>
            {finding.label} · {finding.subject_count}{" "}
            <AdminMessage id={"affected"} />
          </DialogDescription>
        </DialogHeader>
        {finding.recommendation ? (
          <div className="rounded-md bg-muted p-3 text-sm">
            <p className="font-medium">
              <AdminMessage id={"Recommended: "} />
              {finding.recommendation.action}
            </p>
            {finding.recommendation.params && (
              <pre className="mt-1 overflow-auto text-xs">
                {JSON.stringify(finding.recommendation.params, null, 2)}
              </pre>
            )}
          </div>
        ) : (
          <p className="text-sm text-muted-foreground">
            <AdminMessage
              id={
                "Mark it resolved once you have handled its cause. If OpenRails sees it again, it opens anew and alerts again."
              }
            />
          </p>
        )}
        <form.Field name="notes">
          {(field) => (
            <div className="grid gap-1.5">
              <Label htmlFor={adminId("f-notes")}>
                <AdminMessage id={"Notes"} />
              </Label>
              <Textarea
                id={adminId("f-notes")}
                value={field.state.value}
                onBlur={field.handleBlur}
                onChange={(event) => field.handleChange(event.target.value)}
              />
            </div>
          )}
        </form.Field>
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
            onClick={() => resolve("resolve")}
          >
            <AdminMessage id={"Mark resolved"} />
          </Button>
          {canApprove && (
            <Button
              disabled={resolution.isPending}
              onClick={() => resolve("approve")}
            >
              {resolution.isPending ? "Working…" : "Approve recommendation"}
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
            {/* Every hold clears through the hold route, whose gate needs
                configuration's manage even for an erasure hold (the erasure
                route needs provisioning's alone): only the hold route also
                takes the root unlock, and AdminAccess shows no person's
                provisioning permission. */}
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
          ? "Clearing a contact-erasure hold also needs permission to manage the customer directory."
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
                  ? "The waiting contact erasures run: each permanently deletes its customer's message log and notification history. Clearing it here needs permission to manage both the configuration and the customer directory."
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
