import * as React from "react"
import { useQuery } from "@tanstack/react-query"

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
import { Input } from "#orba/components/ui/input"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orba/components/ui/table"
import { useAdminServices } from "#orba/context"
import type { IncidentFilter } from "#orba/lib/api/endpoints"
import {
  useDeploymentIncidents,
  useMerchantConfig,
  useMetrics,
} from "#orba/lib/capabilities"
import { useUrlCursor } from "#orba/lib/cursor-pages"
import { errorText } from "#orba/lib/error-text"
import { formatDate } from "#orba/lib/format"
import { STAT_TILES_4 } from "#orba/lib/tile-grids"
import { selectClass } from "#orba/pages/imports/shared"
import { Link, useSearchParams } from "#orba/router"
import { AdminMessage, useAdminUI } from "#orba/ui-context"
import type { Incident } from "@openrails/billing-ui/wire"

import { IncidentBadges } from "./badges"
import { incidentPath, SEVERITIES, severityTone, STATES } from "./model"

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
  const [params, setParams] = useSearchParams()
  const deployment = root && params.get("scope") === "deployment"
  const status = (STATES.find(([s]) => s === params.get("status"))?.[0] ??
    "open") as Incident["status"]
  const severity = params.get("severity") ?? ""
  const type = params.get("type") ?? ""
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
        <div className="overflow-x-auto rounded-md border">
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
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
              {rows.map((f) => (
                <LinkedTableRow
                  key={f.id}
                  to={incidentPath(f.id)}
                  data-incident={f.id}
                >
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
                      {f.type}
                      {f.subject ? ` · ${f.subject}` : ""}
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
        placeholder={text("Any type, or a prefix like pull.*")}
        onChange={(event) => setTyped(event.target.value)}
        onBlur={apply}
      />
    </form>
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
