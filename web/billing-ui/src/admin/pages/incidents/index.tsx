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
import { useAdminContext, useAdminServices } from "#orba/context"
import type { IncidentFilter } from "#orba/lib/api/endpoints"
import {
  useAccess,
  useAdminUpdates,
  useDeploymentIncidents,
  isDeploymentOnly,
  useIncidentPages,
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
import { useAdminUI } from "#orba/ui-context"
import type { Incident } from "#orck/wire"

import { CreditTakeoverBlastSummary } from "./action-dialog"
import { IncidentBadges } from "./badges"
import {
  actionButtonVariant,
  actionDoes,
  actionGrant,
  actionLabel,
  actionSide,
  actionWritesProvider,
  compareIncidents,
  DRIFT_TYPE_LABELS,
  DRIFT_TYPES,
  INCIDENT_GAUGE_GROUPS,
  incidentBulkActions,
  incidentGaugeGroupTypes,
  incidentPath,
  isDriftType,
  openIncidentsSubtitle,
  parseIncidentTriage,
  resolveIncidentGaugeGroup,
  SEVERITIES,
  severityTone,
  STATES,
  type ActionGrant,
  type IncidentGaugeGroup,
} from "./model"
import {
  aggregateBlastRadius,
  formatBigIntTotals,
  formatZeroAmount,
  incidentListSubtitle,
} from "./summary"

export function IncidentsPage() {
  return useIncidentPages() ? <Incidents /> : null
}

export function IncidentAffectedCount({
  openItems,
  itemsDropped,
}: {
  openItems: number
  itemsDropped: number
}) {
  if (itemsDropped <= 0) {
    return <>{openItems.toLocaleString()}</>
  }
  const tooltip = `${itemsDropped.toLocaleString()} ${
    itemsDropped === 1 ? "sighting" : "sightings"
  } past the 10,000-item cap ${
    itemsDropped === 1 ? "was" : "were"
  } not stored. Repeats of one item count again`
  return (
    <span
      className="inline-flex flex-wrap items-center justify-end gap-1"
      data-testid="incident-affected-overflow"
      title={tooltip}
    >
      <span>{openItems.toLocaleString()}</span>
      <span className="inline-flex items-center rounded border border-amber-500/40 bg-amber-500/15 px-1.5 py-0.5 text-[11px] leading-tight font-semibold whitespace-nowrap text-amber-950 dark:border-amber-400/30 dark:bg-amber-500/20 dark:text-amber-100">
        (+{itemsDropped.toLocaleString()} dropped)
      </span>
    </span>
  )
}

// Incidents lists the merchant's incidents, or a root operator's deployment's,
// filtered in the URL: state (open unless named), severity, type (one, or a
// prefix ending in ".*"), needs_person=1, acknowledged=0, snoozed=1 and
// scope=deployment. A grouped notice links ?type=<type>, the bell's View all
// needs_person=1&acknowledged=0; each row opens its incident's page.
function Incidents() {
  const { id: adminId } = useAdminUI()
  const { adminQueries, queryKeys } = useAdminServices()
  const queryClient = useQueryClient()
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
  // Without a merchant (a host's Deployment area) only the deployment's own
  // incidents exist; a connection bound to one merchant still has it.
  const { activeMerchant } = useAdminContext()
  const access = useAccess()
  const merchantless =
    access !== undefined && isDeploymentOnly(access, activeMerchant.id)
  const deployment =
    root && (merchantless || params.get("scope") === "deployment")
  const status = (STATES.find(([s]) => s === params.get("status"))?.[0] ??
    "open") as Incident["status"]
  const severity = params.get("severity") ?? ""
  const type = params.get("type") ?? ""
  const { group, groupType } = resolveIncidentGaugeGroup(
    params.get("group"),
    type,
    deployment
  )
  const driftFilterActive = !group && (type === "drift.*" || isDriftType(type))
  const needsPerson = status === "open" && params.get("needs_person") === "1"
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
  const listQuery = useQuery({
    ...adminQueries.incidents(filter, {
      limit: pages.size,
      cursor: pages.cursor,
    }),
    enabled: !group,
  })
  const groupOffset =
    group && pages.cursor && /^\d+$/.test(pages.cursor)
      ? Number.parseInt(pages.cursor, 10)
      : 0
  const groupQuery = useQuery({
    queryKey: [
      ...queryKeys.ops(),
      "incidents",
      "group",
      group,
      groupType,
      filter,
      pages.size,
      groupOffset,
    ],
    enabled: Boolean(group),
    queryFn: async () => {
      const def = INCIDENT_GAUGE_GROUPS[group as IncidentGaugeGroup]
      const targetTypes = incidentGaugeGroupTypes(
        group as IncidentGaugeGroup,
        groupType
      )
      const targetCount = groupOffset + pages.size + 1
      let anyMore = false
      const perType = await Promise.all(
        targetTypes.map(async ({ type: targetType }) => {
          const matched: Incident[] = []
          let cursor = ""
          let typeHasMore = false
          const maxPages = 10
          for (let page = 0; page < maxPages; page++) {
            const res = await queryClient.fetchQuery(
              adminQueries.incidents(
                { ...filter, type: targetType },
                { limit: 100, cursor }
              )
            )
            for (const inc of res.data) {
              if (def.matches(inc)) matched.push(inc)
            }
            if (!res.next_cursor) {
              typeHasMore = false
              break
            }
            typeHasMore = true
            if (matched.length >= targetCount) break
            cursor = res.next_cursor
          }
          if (typeHasMore) anyMore = true
          return matched
        })
      )
      const merged = perType.flat().sort(compareIncidents)
      const slice = merged.slice(groupOffset, groupOffset + pages.size)
      const hasMore = merged.length > groupOffset + pages.size || anyMore
      return {
        data: slice,
        next_cursor: hasMore ? String(groupOffset + pages.size) : null,
      }
    },
  })
  const { data, isPending, isFetching, error } = group ? groupQuery : listQuery
  const { data: triageResult } = useQuery({
    ...adminQueries.incidentTriage(),
    enabled: metrics && !deployment,
  })
  const triage = React.useMemo(
    () => parseIncidentTriage(triageResult),
    [triageResult]
  )
  const gauges = triage?.gauges
  const triageCategories = React.useMemo(
    () => triage?.categories ?? [],
    [triage]
  )
  const set = (key: string, value: string) => {
    const next = new URLSearchParams(params)
    if (value) next.set(key, value)
    else next.delete(key)
    if (key === "type" || key === "scope") next.delete("group")
    if (key === "group") next.delete("type")
    next.delete("cursor")
    setParams(next)
  }
  const setGroupType = (targetType: string) => {
    const next = new URLSearchParams(params)
    if (targetType) next.set("type", targetType)
    else next.delete("type")
    next.delete("cursor")
    setParams(next)
  }
  const rows = data?.data ?? []
  const filtered =
    severity ||
    type ||
    group ||
    needsPerson ||
    unacknowledged ||
    status !== "open"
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

  const gaugeTypeHref = (targetType: string) => {
    const next = new URLSearchParams(params)
    next.delete("status")
    next.delete("group")
    next.delete("cursor")
    if (type === targetType) next.delete("type")
    else next.set("type", targetType)
    const qs = next.toString()
    return qs ? `/ops/incidents?${qs}` : "/ops/incidents"
  }
  const gaugeGroupHref = (targetGroup: IncidentGaugeGroup) => {
    const next = new URLSearchParams(params)
    next.delete("status")
    next.delete("type")
    next.delete("cursor")
    if (group === targetGroup) next.delete("group")
    else next.set("group", targetGroup)
    const qs = next.toString()
    return qs ? `/ops/incidents?${qs}` : "/ops/incidents"
  }
  const openGaugeActive = !filtered
  const showOpenTriageCounts =
    !deployment && status === "open" && Boolean(triage)
  const showTriageStrip =
    showOpenTriageCounts &&
    Boolean(triage && triage.total > 0 && triageCategories.length > 0)
  const hasTriageDriftChip =
    showTriageStrip && triageCategories.some((cat) => cat.prefix === "drift")

  return (
    <div className="flex flex-col gap-4">
      <h1 className="text-2xl font-semibold tracking-tight">Incidents</h1>
      {gauges && !deployment && (
        <div className={STAT_TILES_4}>
          {/* Each gauge says what is wrong with the money, not what the
              check is called. */}
          <Gauge
            label="Open incidents"
            value={gauges.total_open}
            detail={openIncidentsSubtitle(triage)}
            to="/ops/incidents"
            active={openGaugeActive}
            testId="gauge-open-incidents"
          />
          <Gauge
            label="Paying, no access"
            value={gauges.orphaned_members}
            alert
            to={gaugeGroupHref("orphaned")}
            active={status === "open" && group === "orphaned"}
            testId="gauge-paying-no-access"
          />
          <Gauge
            label="Access, not paying"
            value={gauges.freeloaders}
            alert
            to={gaugeGroupHref("freeloader")}
            active={status === "open" && group === "freeloader"}
            testId="gauge-access-not-paying"
          />
          <Gauge
            label="Charged twice"
            value={gauges.duplicate_coverage}
            alert
            to={gaugeTypeHref("drift.duplicate_billing")}
            active={status === "open" && type === "drift.duplicate_billing"}
            testId="gauge-charged-twice"
          />
        </div>
      )}
      {showTriageStrip && (
        <div
          className="flex flex-wrap items-center gap-1.5 rounded-md border bg-muted/30 px-3 py-2 text-xs"
          role="group"
          aria-label="Incident triage breakdown"
          data-testid="incidents-triage-strip"
        >
          <span className="mr-1 font-medium text-muted-foreground">
            Open by category:
          </span>
          {triageCategories.map((cat) => {
            const active =
              !group &&
              (type === cat.filterType ||
                (cat.filterType.endsWith(".*") &&
                  type.startsWith(`${cat.prefix}.`)))
            return (
              <Button
                key={cat.prefix}
                size="sm"
                variant={active ? "default" : "outline"}
                aria-pressed={active}
                data-testid={
                  cat.prefix === "drift" ? "filter-drift" : undefined
                }
                className="h-7 px-2.5 text-xs"
                onClick={() => set("type", active ? "" : cat.filterType)}
              >
                {cat.label}
                <span className="ml-1.5 tabular-nums opacity-75">
                  {cat.count.toLocaleString()}
                </span>
              </Button>
            )
          })}
        </div>
      )}
      <div className="flex flex-wrap items-end gap-3">
        {root && !merchantless && (
          <>
            <div className="flex gap-1" role="group" aria-label="Scope">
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
                  {label}
                </Button>
              ))}
            </div>
            <div
              className="mb-1 h-6 w-px bg-border"
              aria-hidden="true"
              data-testid="incidents-scope-divider"
            />
          </>
        )}
        <div className="flex gap-1" role="group" aria-label="State">
          {STATES.map(([value, label]) => (
            <Button
              key={value}
              size="sm"
              variant={status === value ? "default" : "outline"}
              aria-pressed={status === value}
              onClick={() => set("status", value === "open" ? "" : value)}
            >
              {label}
            </Button>
          ))}
        </div>
        <div className="grid gap-1">
          <label
            className="text-xs text-muted-foreground"
            htmlFor={adminId("incident-severity")}
          >
            Severity
          </label>
          <select
            id={adminId("incident-severity")}
            className={selectClass}
            value={severity}
            onChange={(event) => set("severity", event.target.value)}
          >
            <option value="">All severities</option>
            {SEVERITIES.map((s) => (
              <option key={s} value={s}>
                {s}
              </option>
            ))}
          </select>
        </div>
        <TypeFilter key={type} type={type} onChange={(t) => set("type", t)} />
        {!deployment && !hasTriageDriftChip && (
          <Button
            size="sm"
            variant={driftFilterActive ? "default" : "outline"}
            aria-pressed={driftFilterActive}
            data-testid="filter-drift"
            onClick={() => set("type", driftFilterActive ? "" : "drift.*")}
          >
            Drift
            {showOpenTriageCounts && triage && triage.driftCount > 0 && (
              <span className="ml-1.5 tabular-nums opacity-75">
                {triage.driftCount.toLocaleString()}
              </span>
            )}
          </Button>
        )}
        {status === "open" && (
          <Button
            size="sm"
            variant={needsPerson ? "default" : "outline"}
            aria-pressed={needsPerson}
            data-testid="filter-needs-person"
            onClick={() => set("needs_person", needsPerson ? "" : "1")}
          >
            Needs a person
            {showOpenTriageCounts && triage && triage.needsPerson > 0 && (
              <span className="ml-1.5 tabular-nums opacity-75">
                {triage.needsPerson.toLocaleString()}
              </span>
            )}
          </Button>
        )}
        <Button
          size="sm"
          variant={unacknowledged ? "default" : "outline"}
          aria-pressed={unacknowledged}
          onClick={() => set("acknowledged", unacknowledged ? "" : "0")}
        >
          Not acknowledged
        </Button>
        {status === "open" && (
          <Button
            size="sm"
            variant="ghost"
            aria-pressed={snoozed}
            onClick={() => set("snoozed", snoozed ? "" : "1")}
          >
            {snoozed ? "Hide snoozed" : "Show snoozed"}
          </Button>
        )}
      </div>
      {!deployment && group && (
        <div
          className="flex flex-wrap items-center gap-1.5"
          role="group"
          aria-label={INCIDENT_GAUGE_GROUPS[group].label}
          data-testid="gauge-group-filters"
        >
          <span className="mr-1 text-xs font-medium text-muted-foreground">
            {INCIDENT_GAUGE_GROUPS[group].label}:
          </span>
          <Button
            size="sm"
            variant={!groupType ? "default" : "outline"}
            aria-pressed={!groupType}
            onClick={() => setGroupType("")}
          >
            All matching
          </Button>
          {INCIDENT_GAUGE_GROUPS[group].types.map((entry) => (
            <Button
              key={entry.type}
              size="sm"
              variant={groupType === entry.type ? "default" : "outline"}
              aria-pressed={groupType === entry.type}
              onClick={() =>
                setGroupType(groupType === entry.type ? "" : entry.type)
              }
            >
              {entry.label}
            </Button>
          ))}
          <Button size="sm" variant="ghost" onClick={() => set("group", "")}>
            Clear
          </Button>
        </div>
      )}
      {!deployment && driftFilterActive && (
        <div
          className="flex flex-wrap items-center gap-1.5"
          role="group"
          aria-label="Drift type"
          data-testid="drift-type-filters"
        >
          <Button
            size="sm"
            variant={type === "drift.*" ? "default" : "outline"}
            aria-pressed={type === "drift.*"}
            onClick={() => set("type", "drift.*")}
          >
            All drift
          </Button>
          {DRIFT_TYPES.map((dt) => (
            <Button
              key={dt}
              size="sm"
              variant={type === dt ? "default" : "outline"}
              aria-pressed={type === dt}
              onClick={() => set("type", dt)}
            >
              {DRIFT_TYPE_LABELS[dt]}
            </Button>
          ))}
        </div>
      )}
      {error ? (
        <p role="alert" className="text-sm text-destructive">
          {errorText(error).text}
        </p>
      ) : isPending ? (
        <p className="text-sm text-muted-foreground">Loading…</p>
      ) : !rows.length ? (
        <p className="text-sm text-muted-foreground">
          {filtered
            ? "No incidents match these filters."
            : "Nothing needs attention right now."}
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
                  {selectedIncidents.length} selected
                </span>
                <Button
                  size="sm"
                  variant="ghost"
                  onClick={() => setSelectedIds(new Set())}
                >
                  Clear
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
                    {actionLabel(action, sharedType)} (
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
                        aria-label="Select all"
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
                        {h}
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
                              aria-label="Select incident"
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
                          {f.severity}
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
                        <IncidentAffectedCount
                          openItems={f.open_items}
                          itemsDropped={f.items_dropped}
                        />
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

const INCIDENT_TYPE_SUGGESTIONS: [string, string][] = [
  ["drift.*", "All drift issues"],
  ["drift.duplicate_billing", "Customer billed twice"],
  ["drift.still_billing_canceled", "Canceled subscription still billing"],
  ["drift.unlinked_schedule", "Unlinked provider schedule"],
  ["drift.provider_ended", "Ended at provider"],
  ["drift.terms_mismatch", "Recurring terms mismatch"],
  ["drift.wrong_account", "Wrong provider account"],
  ["access.*", "All access issues"],
  ["access.missing", "Paid without access"],
  ["access.unjustified", "Access without a paid source"],
  ["access.refunded", "Refunded payment access not revoked"],
  ["pull.*", "All provider read issues"],
  ["pull.charge.after_cancel", "Charged after cancellation"],
  ["pull.reversal.unlinked", "Reversal of an unknown sale"],
  ["hold.*", "All holds"],
  ["hold.controls", "Held by merchant controls"],
  ["provider.unapplied", "Unapplied provider facts"],
  ["orphan.unplaced", "Unplaced provider facts"],
]

// TypeFilter takes one incident type, or a prefix ending in ".*", applied on
// Enter or on leaving the field.
function TypeFilter({
  type,
  onChange,
}: {
  type: string
  onChange: (type: string) => void
}) {
  const { id: adminId } = useAdminUI()
  const [typed, setTyped] = React.useState(type)
  const listId = adminId("incident-type-options")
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
        Issue type
      </label>
      <Input
        id={adminId("incident-type")}
        list={listId}
        className="h-8 w-56"
        value={typed}
        placeholder="Filter by issue type..."
        onChange={(event) => setTyped(event.target.value)}
        onBlur={apply}
      />
      <datalist id={listId}>
        {INCIDENT_TYPE_SUGGESTIONS.map(([value, label]) => (
          <option key={value} value={value} label={label} />
        ))}
      </datalist>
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
  const { id: adminId } = useAdminUI()
  const { adminMutations, adminQueries, toast } = useAdminServices()
  const queryClient = useQueryClient()
  const acting = useMutation(adminMutations.actOnIncident(queryClient))
  const provider = actionWritesProvider(action)
  const destructiveProvider =
    action === "cancel_and_refund" ||
    action === "credit_and_takeover" ||
    action === "refund_charge" ||
    action === "cancel_provider_schedule"
  const { data: controls } = useQuery({
    ...adminQueries.merchantControls(),
    enabled: provider,
  })
  const [reason, setReason] = React.useState("")
  const [busy, setBusy] = React.useState(false)
  const trimmed = reason.trim()
  const label = actionLabel(action, incidentType)
  const description = actionDoes(action, incidentType)
  const bulkBlast = aggregateBlastRadius(incidents.map((inc) => inc.evidence))
  const bulkTotalBilled = formatBigIntTotals(bulkBlast.totalBilledByCurrency)
  const bulkRefund = formatBigIntTotals(bulkBlast.recommendedRefundByCurrency)
  const bulkCredit = formatBigIntTotals(bulkBlast.overlapNetByCurrency)
  const bulkRefundable180d = formatBigIntTotals(
    bulkBlast.refundable180dByCurrency
  )
  const bulkOlderCreditOnly = formatBigIntTotals(
    bulkBlast.nonRefundableOlderByCurrency
  )
  const confirmVariant =
    actionSide(action) === "match_psp" ||
    action === "credit_and_takeover" ||
    action === "grant_access"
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
          failures.push(`${inc.id}: ${errorText(err).text}`)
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
            {"Applies to "}
            {incidents.length}
            {incidents.length === 1
              ? " selected incident."
              : " selected incidents."}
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
                  <span className="text-muted-foreground">Total billed: </span>
                  <span className="font-medium">{bulkTotalBilled}</span>
                </p>
              )}
              {action === "credit_and_takeover" ? (
                <CreditTakeoverBlastSummary
                  creditAmount={bulkCredit}
                  refundable180d={bulkRefundable180d}
                  refundable180dCount={bulkBlast.refundable180dCount}
                  olderCreditOnly={bulkOlderCreditOnly}
                />
              ) : action === "cancel_and_refund" ? (
                <p>
                  <span className="text-muted-foreground">
                    Estimated refund:{" "}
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
                  <span className="text-muted-foreground">Refund issued: </span>
                  <span className="font-medium">
                    {formatZeroAmount()} (no refund)
                  </span>
                </p>
              ) : null}
            </div>
          )}
          {provider && controls?.writes === "readonly" && (
            <p className="font-medium" data-testid="writes-note">
              This merchant is read-only: its provider writes wait until writes
              are turned on.
            </p>
          )}
          {destructiveProvider && controls?.destructive_armed === false && (
            <p className="font-medium" data-testid="disarmed-note">
              Destructive actions are disarmed for this merchant: external
              provider cancels, deletes, and refunds wait in Provider Outbox
              until armed.
            </p>
          )}
        </div>
        <div className="grid gap-1.5">
          <Label htmlFor={adminId("bulk-incident-reason")}>
            Reason (required)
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
            Cancel
          </Button>
          <Button
            variant={confirmVariant}
            disabled={busy || !trimmed}
            onClick={() => void submit()}
          >
            {busy ? "Working…" : `${label} (${incidents.length})`}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

function Gauge({
  label,
  value,
  detail,
  alert,
  to,
  active,
  testId,
}: {
  label: string
  value: number
  detail?: string
  alert?: boolean
  to: string
  active?: boolean
  testId?: string
}) {
  return (
    <Link
      to={to}
      aria-current={active ? "true" : undefined}
      data-testid={testId}
      className="block rounded-xl focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
    >
      <Card
        className={`h-full transition-colors hover:border-primary/50 hover:bg-muted/30 ${active ? "border-primary ring-1 ring-primary/40" : ""}`}
      >
        <CardHeader className="pb-1">
          <CardTitle className="text-xs font-normal text-muted-foreground uppercase">
            {label}
          </CardTitle>
        </CardHeader>
        <CardContent>
          <p
            className={`text-2xl font-semibold tabular-nums ${alert && value > 0 ? "text-failed" : ""}`}
          >
            {value.toLocaleString()}
          </p>
          {detail && (
            <p
              className="mt-1 text-xs text-muted-foreground"
              data-testid="gauge-detail"
            >
              {detail}
            </p>
          )}
        </CardContent>
      </Card>
    </Link>
  )
}
