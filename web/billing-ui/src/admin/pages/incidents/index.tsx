import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"

import { CursorPager } from "#orba/components/cursor-pager"
import { LinkedTableRow } from "#orba/components/linked-table-row"
import { Badge } from "#orba/components/ui/badge"
import { Button } from "#orba/components/ui/button"
import {
  Card,
  CardContent,
  CardHeader,
  CardTitle,
} from "#orba/components/ui/card"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "#orba/components/ui/dialog"
import { Input } from "#orba/components/ui/input"
import { Label } from "#orba/components/ui/label"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orba/components/ui/table"
import { Textarea } from "#orba/components/ui/textarea"
import { useAdminServices } from "#orba/context"
import type { IncidentFilter } from "#orba/lib/api/endpoints"
import {
  useAdminUpdates,
  useDeploymentIncidents,
  useMerchantConfig,
  useMerchantConfigUpdates,
  useMetrics,
  usePendingActionsUpdates,
} from "#orba/lib/capabilities"
import { useUrlCursor } from "#orba/lib/cursor-pages"
import { DIALOG_FORM } from "#orba/lib/dialog-width"
import { errorText } from "#orba/lib/error-text"
import { formatDate } from "#orba/lib/format"
import { STAT_TILES_4 } from "#orba/lib/tile-grids"
import { selectClass } from "#orba/pages/imports/shared"
import { Link, useSearchParams } from "#orba/router"
import { AdminMessage, useAdminUI } from "#orba/ui-context"
import type { Incident } from "#orck/wire"

import { IncidentBadges } from "./badges"
import {
  actionButtonVariant,
  actionDoes,
  actionGrant,
  actionLabel,
  actionSide,
  actionWritesProvider,
  DRIFT_TYPE_LABELS,
  DRIFT_TYPES,
  incidentBulkActions,
  incidentPath,
  isDriftType,
  SEVERITIES,
  severityTone,
  STATES,
  type ActionGrant,
} from "./model"
import {
  aggregateBlastRadius,
  formatBigIntTotals,
  formatZeroAmount,
  incidentListSubtitle,
} from "./summary"

export function IncidentsPage() {
  return useMerchantConfig() ? <Incidents /> : null
}

// Incidents lists the merchant's incidents, or a root operator's deployment's,
// filtered in the URL: state (open unless named), severity, type (one, or a
// prefix ending in ".*"), needs_person=1, acknowledged=0, snoozed=1 and
// scope=deployment. A grouped notice links ?type=<type>, the bell's View all
// needs_person=1&acknowledged=0; each row opens its incident's page.
function Incidents() {
  const { text, id: adminId } = useAdminUI()
  const { adminQueries } = useAdminServices()
  const root = useDeploymentIncidents()
  const metrics = useMetrics()
  const configUpdates = useMerchantConfigUpdates()
  const customerUpdates = useAdminUpdates()
  const pendingUpdates = usePendingActionsUpdates()
  const may = (action: string) => {
    const grants: Record<ActionGrant, boolean> = {
      customer: customerUpdates,
      pending: pendingUpdates,
    }
    return configUpdates && grants[actionGrant(action)]
  }
  const [params, setParams] = useSearchParams()
  const [selectedIds, setSelectedIds] = React.useState<Set<string>>(
    () => new Set()
  )
  const [bulkAction, setBulkAction] = React.useState<string | null>(null)
  const deployment = root && params.get("scope") === "deployment"
  const status = (STATES.find(([s]) => s === params.get("status"))?.[0] ??
    "open") as Incident["status"]
  const severity = params.get("severity") ?? ""
  const type = params.get("type") ?? ""
  const driftFilterActive = type === "drift.*" || isDriftType(type)
  const needsPerson = params.get("needs_person") === "1"
  const unacknowledged = params.get("acknowledged") === "0"
  const snoozed = status === "open" && params.get("snoozed") === "1"
  const filter: IncidentFilter = {
    scope: deployment ? "deployment" : undefined,
    status,
    severity: severity || undefined,
    type: type || undefined,
    needs_person: needsPerson || undefined,
    acknowledged: unacknowledged ? false : undefined,
    include_snoozed: snoozed || undefined,
  }
  const pages = useUrlCursor(25)
  const { data, isPending, isFetching, error } = useQuery(
    adminQueries.incidents(filter, { limit: pages.size, cursor: pages.cursor })
  )
  const { data: gauges } = useQuery({
    ...adminQueries.incidentGauges(),
    enabled: metrics && !deployment,
  })
  const set = (key: string, value: string) => {
    const next = new URLSearchParams(params)
    if (value) next.set(key, value)
    else next.delete(key)
    next.delete("cursor")
    setParams(next)
  }
  const rows = data?.data ?? []
  const filtered =
    severity || type || needsPerson || unacknowledged || status !== "open"
  const selectableActions = (f: Incident) => incidentBulkActions(f).filter(may)
  const selectableRows = rows.filter((f) => selectableActions(f).length > 0)
  const showSelect =
    !deployment && status === "open" && selectableRows.length > 0
  const selectedIncidents = selectableRows.filter((f) => selectedIds.has(f.id))
  const sharedBulkActions =
    selectedIncidents.length > 0
      ? selectableActions(selectedIncidents[0]).filter((a) =>
          selectedIncidents.every((f) => selectableActions(f).includes(a))
        )
      : []
  const sharedType =
    selectedIncidents.length > 0 &&
    selectedIncidents.every((f) => f.type === selectedIncidents[0].type)
      ? selectedIncidents[0].type
      : undefined
  const allSelected =
    selectableRows.length > 0 &&
    selectableRows.every((f) => selectedIds.has(f.id))
  const toggleRow = (id: string) => {
    setSelectedIds((prev) => {
      const next = new Set(prev)
      if (next.has(id)) next.delete(id)
      else next.add(id)
      return next
    })
  }
  const toggleAll = () => {
    if (allSelected) setSelectedIds(new Set())
    else setSelectedIds(new Set(selectableRows.map((f) => f.id)))
  }

  return (
    <div className="flex flex-col gap-4">
      <h1 className="text-2xl font-semibold tracking-tight">
        <AdminMessage id={"Incidents"} />
      </h1>
      {gauges && !deployment && (
        <div className={STAT_TILES_4}>
          {/* Each gauge says what is wrong with the money, not what the
              check is called. */}
          <Gauge label={text("Open incidents")} value={gauges.total_open} />
          <Gauge
            label={text("Paying, no access")}
            value={gauges.orphaned_members}
            alert
          />
          <Gauge
            label={text("Access, not paying")}
            value={gauges.freeloaders}
            alert
          />
          <Gauge
            label={text("Charged twice")}
            value={gauges.duplicate_coverage}
            alert
          />
        </div>
      )}
      <div className="flex flex-wrap items-end gap-3">
        {root && (
          <div className="flex gap-1" role="group" aria-label={text("Scope")}>
            {[
              ["", "This merchant"],
              ["deployment", "Deployment"],
            ].map(([value, label]) => (
              <Button
                key={label}
                size="sm"
                variant={deployment === !!value ? "default" : "outline"}
                aria-pressed={deployment === !!value}
                onClick={() => set("scope", value)}
              >
                {text(label)}
              </Button>
            ))}
          </div>
        )}
        <div className="flex gap-1" role="group" aria-label={text("State")}>
          {STATES.map(([value, label]) => (
            <Button
              key={value}
              size="sm"
              variant={status === value ? "default" : "outline"}
              aria-pressed={status === value}
              onClick={() => set("status", value === "open" ? "" : value)}
            >
              {text(label)}
            </Button>
          ))}
        </div>
        <div className="grid gap-1">
          <label
            className="text-xs text-muted-foreground"
            htmlFor={adminId("incident-severity")}
          >
            <AdminMessage id={"Severity"} />
          </label>
          <select
            id={adminId("incident-severity")}
            className={selectClass}
            value={severity}
            onChange={(event) => set("severity", event.target.value)}
          >
            <option value="">{text("All severities")}</option>
            {SEVERITIES.map((s) => (
              <option key={s} value={s}>
                {text(s)}
              </option>
            ))}
          </select>
        </div>
        <TypeFilter key={type} type={type} onChange={(t) => set("type", t)} />
        {!deployment && (
          <Button
            size="sm"
            variant={driftFilterActive ? "default" : "outline"}
            aria-pressed={driftFilterActive}
            data-testid="filter-drift"
            onClick={() => set("type", driftFilterActive ? "" : "drift.*")}
          >
            <AdminMessage id={"Drift"} />
          </Button>
        )}
        <Button
          size="sm"
          variant={needsPerson ? "default" : "outline"}
          aria-pressed={needsPerson}
          onClick={() => set("needs_person", needsPerson ? "" : "1")}
        >
          <AdminMessage id={"Needs a person"} />
        </Button>
        <Button
          size="sm"
          variant={unacknowledged ? "default" : "outline"}
          aria-pressed={unacknowledged}
          onClick={() => set("acknowledged", unacknowledged ? "" : "0")}
        >
          <AdminMessage id={"Not acknowledged"} />
        </Button>
        {status === "open" && (
          <Button
            size="sm"
            variant="ghost"
            aria-pressed={snoozed}
            onClick={() => set("snoozed", snoozed ? "" : "1")}
          >
            <AdminMessage id={snoozed ? "Hide snoozed" : "Show snoozed"} />
          </Button>
        )}
      </div>
      {!deployment && driftFilterActive && (
        <div
          className="flex flex-wrap items-center gap-1.5"
          role="group"
          aria-label={text("Drift type")}
          data-testid="drift-type-filters"
        >
          <Button
            size="sm"
            variant={type === "drift.*" ? "default" : "outline"}
            aria-pressed={type === "drift.*"}
            onClick={() => set("type", "drift.*")}
          >
            <AdminMessage id={"All drift"} />
          </Button>
          {DRIFT_TYPES.map((dt) => (
            <Button
              key={dt}
              size="sm"
              variant={type === dt ? "default" : "outline"}
              aria-pressed={type === dt}
              onClick={() => set("type", dt)}
            >
              {text(DRIFT_TYPE_LABELS[dt])}
            </Button>
          ))}
        </div>
      )}
      {error ? (
        <p role="alert" className="text-sm text-destructive">
          {text(errorText(error).text)}
        </p>
      ) : isPending ? (
        <p className="text-sm text-muted-foreground">
          <AdminMessage id={"Loading…"} />
        </p>
      ) : !rows.length ? (
        <p className="text-sm text-muted-foreground">
          <AdminMessage
            id={
              filtered
                ? "No incidents match these filters."
                : "Nothing needs attention right now."
            }
          />
        </p>
      ) : (
        <>
          {showSelect && selectedIncidents.length > 0 && (
            <div
              className="flex flex-wrap items-center justify-between gap-2 rounded-md border bg-muted/40 px-3 py-2 text-xs"
              data-testid="incidents-bulk-bar"
            >
              <div className="flex items-center gap-2">
                <span className="font-medium">
                  {selectedIncidents.length} {text("selected")}
                </span>
                <Button
                  size="sm"
                  variant="ghost"
                  onClick={() => setSelectedIds(new Set())}
                >
                  <AdminMessage id={"Clear"} />
                </Button>
              </div>
              <div className="flex flex-wrap items-center gap-1.5">
                {sharedBulkActions.map((action) => (
                  <Button
                    key={action}
                    size="sm"
                    variant={actionButtonVariant(action, sharedBulkActions)}
                    onClick={() => setBulkAction(action)}
                  >
                    {text(actionLabel(action, sharedType))} (
                    {selectedIncidents.length})
                  </Button>
                ))}
              </div>
            </div>
          )}
          <div className="overflow-x-auto rounded-md border">
            <Table>
              <TableHeader>
                <TableRow className="hover:bg-transparent">
                  {showSelect && (
                    <TableHead className="w-8">
                      <input
                        type="checkbox"
                        aria-label={text("Select all")}
                        checked={allSelected}
                        onChange={toggleAll}
                      />
                    </TableHead>
                  )}
                  {["Severity", "Incident", "Affected", "Status", "Opened"].map(
                    (h) => (
                      <TableHead
                        key={h}
                        className={`text-muted-foreground ${h === "Affected" ? "text-right" : ""}`}
                      >
                        {text(h)}
                      </TableHead>
                    )
                  )}
                </TableRow>
              </TableHeader>
              <TableBody>
                {rows.map((f) => {
                  const selectable = selectableActions(f).length > 0
                  return (
                    <LinkedTableRow
                      key={f.id}
                      to={incidentPath(f.id)}
                      data-incident={f.id}
                    >
                      {showSelect && (
                        <TableCell
                          className="w-8"
                          onClick={(event) => event.stopPropagation()}
                        >
                          {selectable && (
                            <input
                              type="checkbox"
                              aria-label={text("Select incident")}
                              checked={selectedIds.has(f.id)}
                              onChange={() => toggleRow(f.id)}
                            />
                          )}
                        </TableCell>
                      )}
                      <TableCell>
                        <Badge
                          variant="secondary"
                          className={severityTone[f.severity] ?? ""}
                        >
                          {text(f.severity)}
                        </Badge>
                      </TableCell>
                      <TableCell className="min-w-48 whitespace-normal">
                        <Link
                          className="text-sm font-medium underline-offset-2 hover:underline"
                          to={incidentPath(f.id)}
                        >
                          {f.label}
                        </Link>
                        <p className="text-xs [overflow-wrap:anywhere] text-muted-foreground">
                          {incidentListSubtitle(f)}
                        </p>
                      </TableCell>
                      <TableCell className="text-right tabular-nums">
                        {f.open_items}
                      </TableCell>
                      <TableCell>
                        <IncidentBadges incident={f} />
                      </TableCell>
                      <TableCell className="min-w-24 whitespace-normal">
                        {formatDate(f.opened_at)}
                      </TableCell>
                    </LinkedTableRow>
                  )
                })}
              </TableBody>
            </Table>
          </div>
          {bulkAction && selectedIncidents.length > 0 && (
            <BulkIncidentsDialog
              action={bulkAction}
              incidentType={sharedType}
              incidents={selectedIncidents}
              onDone={(failedIds) => setSelectedIds(new Set(failedIds))}
              onClose={() => setBulkAction(null)}
            />
          )}
        </>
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

// TypeFilter takes one incident type, or a prefix ending in ".*", applied on
// Enter or on leaving the field.
function TypeFilter({
  type,
  onChange,
}: {
  type: string
  onChange: (type: string) => void
}) {
  const { text, id: adminId } = useAdminUI()
  const [typed, setTyped] = React.useState(type)
  const apply = () => {
    if (typed.trim() !== type) onChange(typed.trim())
  }
  return (
    <form
      className="grid gap-1"
      onSubmit={(event) => {
        event.preventDefault()
        apply()
      }}
    >
      <label
        className="text-xs text-muted-foreground"
        htmlFor={adminId("incident-type")}
      >
        <AdminMessage id={"Type"} />
      </label>
      <Input
        id={adminId("incident-type")}
        className="h-8 w-56"
        value={typed}
        placeholder={text("Any type, or a prefix like drift.*")}
        onChange={(event) => setTyped(event.target.value)}
        onBlur={apply}
      />
    </form>
  )
}

const REASON_BYTES = 1024

function BulkIncidentsDialog({
  action,
  incidentType,
  incidents,
  onDone,
  onClose,
}: {
  action: string
  incidentType?: string
  incidents: Incident[]
  onDone: (failedIds: string[]) => void
  onClose: () => void
}) {
  const { text, id: adminId } = useAdminUI()
  const { adminMutations, adminQueries, toast } = useAdminServices()
  const queryClient = useQueryClient()
  const acting = useMutation(adminMutations.actOnIncident(queryClient))
  const provider = actionWritesProvider(action)
  const destructiveProvider =
    action === "cancel_and_refund" ||
    action === "refund_charge" ||
    action === "cancel_provider_schedule"
  const { data: controls } = useQuery({
    ...adminQueries.merchantControls(),
    enabled: provider,
  })
  const [reason, setReason] = React.useState("")
  const [busy, setBusy] = React.useState(false)
  const trimmed = reason.trim()
  const label = text(actionLabel(action, incidentType))
  const description = text(actionDoes(action, incidentType))
  const bulkBlast = aggregateBlastRadius(incidents.map((inc) => inc.evidence))
  const bulkTotalBilled = formatBigIntTotals(bulkBlast.totalBilledByCurrency)
  const bulkRefund = formatBigIntTotals(bulkBlast.recommendedRefundByCurrency)
  const confirmVariant =
    actionSide(action) === "match_psp" || action === "grant_access"
      ? "default"
      : "destructive"

  const submit = async () => {
    setBusy(true)
    let queued = 0
    let completed = 0
    let skipped = 0
    const failedIds: string[] = []
    const failures: string[] = []
    try {
      for (const inc of incidents) {
        try {
          const result = await acting.mutateAsync({
            id: inc.id,
            action,
            reason: trimmed,
          })
          for (const d of result.done) {
            if (d.outcome === "queued") queued++
            else if (d.outcome === "completed") completed++
            else if (d.outcome === "skipped") skipped++
          }
        } catch (err) {
          failedIds.push(inc.id)
          failures.push(`${inc.id}: ${text(errorText(err).text)}`)
        }
      }
      const parts = [
        completed && `${completed} done`,
        queued && `${queued} queued`,
        skipped && `${skipped} skipped`,
        failedIds.length && `${failedIds.length} failed`,
      ].filter(Boolean)
      const heading = `${label}: ${parts.join(", ") || "nothing to do"}`
      if (failedIds.length > 0) {
        toast.warning(heading, { description: failures.slice(0, 3).join("; ") })
      } else {
        toast.success(heading)
      }
      onDone(failedIds)
      onClose()
    } finally {
      setBusy(false)
    }
  }

  return (
    <Dialog open onOpenChange={(o) => !o && !busy && onClose()}>
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>{label}?</DialogTitle>
          <DialogDescription>
            {text("Applies to ")}
            {incidents.length}
            {text(
              incidents.length === 1
                ? " selected incident."
                : " selected incidents."
            )}
          </DialogDescription>
        </DialogHeader>
        <div className="grid gap-2 text-sm">
          <p>{description}</p>
          {bulkBlast.itemCount > 0 && (
            <div
              className="grid gap-1 rounded-md border bg-muted/30 p-2.5 text-xs"
              data-testid="bulk-blast-radius"
            >
              {bulkTotalBilled && (
                <p>
                  <span className="text-muted-foreground">
                    {text("Total billed")}:{" "}
                  </span>
                  <span className="font-medium">{bulkTotalBilled}</span>
                </p>
              )}
              {action === "cancel_and_refund" ? (
                <p>
                  <span className="text-muted-foreground">
                    {text("Estimated refund")}:{" "}
                  </span>
                  <span className="font-medium">
                    {bulkRefund ?? formatZeroAmount()}
                    {bulkBlast.refundableChargeCount > 0
                      ? ` (${bulkBlast.refundableChargeCount})`
                      : ""}
                  </span>
                </p>
              ) : action === "cancel_provider_schedule" ||
                action === "adopt_or_revive" ? (
                <p>
                  <span className="text-muted-foreground">
                    {text("Refund issued")}:{" "}
                  </span>
                  <span className="font-medium">
                    {formatZeroAmount()} ({text("no refund")})
                  </span>
                </p>
              ) : null}
            </div>
          )}
          {provider && controls?.writes === "readonly" && (
            <p className="font-medium" data-testid="writes-note">
              <AdminMessage
                id={
                  "This merchant is read-only: its provider writes wait until writes are turned on."
                }
              />
            </p>
          )}
          {destructiveProvider && controls?.destructive_armed === false && (
            <p className="font-medium" data-testid="disarmed-note">
              <AdminMessage
                id={
                  "Destructive actions are disarmed for this merchant: external provider cancels, deletes, and refunds wait in Provider Outbox until armed."
                }
              />
            </p>
          )}
        </div>
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("bulk-incident-reason")}>
            <AdminMessage id={"Reason (required)"} />
          </Label>
          <Textarea
            id={adminId("bulk-incident-reason")}
            value={reason}
            onChange={(event) => {
              const next = event.target.value
              if (new TextEncoder().encode(next).length <= REASON_BYTES)
                setReason(next)
            }}
          />
        </div>
        <DialogFooter>
          <Button variant="outline" disabled={busy} onClick={onClose}>
            <AdminMessage id={"Cancel"} />
          </Button>
          <Button
            variant={confirmVariant}
            disabled={busy || !trimmed}
            onClick={() => void submit()}
          >
            {busy ? text("Working…") : `${label} (${incidents.length})`}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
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
