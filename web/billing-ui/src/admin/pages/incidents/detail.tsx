import * as React from "react"
import { useQuery } from "@tanstack/react-query"

import { MissingRecord } from "#orba/components/missing-record"
import { Badge } from "#orba/components/ui/badge"
import { TooltipProvider } from "#orba/components/ui/tooltip"
import { useAdminServices } from "#orba/context"
import { useMerchantConfig, usePendingActions } from "#orba/lib/capabilities"
import { useCursorPages } from "#orba/lib/cursor-pages"
import { formatDate } from "#orba/lib/format"
import { Link, useParams } from "#orba/router"
import type { Incident } from "#orck/wire"

import { IncidentBadges } from "./badges"
import { IncidentControls } from "./controls"
import { Body, TechnicalDetails } from "./evidence-body"
import { IncidentItems } from "./items-section"
import { isDriftType, severityTone } from "./model"
import {
  evidenceMatches,
  extractIncidentFacts,
  hasTicketSummary,
  sanitizedRecord,
} from "./summary"
import { IncidentSummaryCard } from "./summary-card"

export function IncidentDetailPage() {
  return useMerchantConfig() ? <IncidentDetailLoader /> : null
}

function IncidentDetailLoader() {
  const { id = "" } = useParams()
  const { adminQueries } = useAdminServices()
  const {
    data: incident,
    isPending,
    error,
  } = useQuery(adminQueries.incident(id))
  if (isPending)
    return <p className="text-sm text-muted-foreground">Loading…</p>
  if (!incident)
    return (
      <MissingRecord
        title="Incident not found"
        error={error}
        back="/ops/incidents"
        backLabel="Incidents"
      />
    )
  return <IncidentDetail incident={incident} />
}

// IncidentDetail is one incident: a plain-English ticket summary with live
// customer context, primary remediation controls, records it is about, and
// raw technical details tucked away. Notices link here.
function IncidentDetail({ incident }: { incident: Incident }) {
  const { adminQueries } = useAdminServices()
  const canReadOutbox = usePendingActions()
  const open = incident.status === "open"
  const pages = useCursorPages(incident.id, 25)
  const itemsQuery = useQuery(
    adminQueries.incidentItems(
      incident.id,
      { limit: pages.size, cursor: pages.cursor },
      !open
    )
  )
  const rows = itemsQuery.data?.data ?? []
  const singleItem =
    rows.length === 1 && !itemsQuery.data?.next_cursor ? rows[0] : undefined
  const facts = extractIncidentFacts(incident, singleItem?.body)
  const isDrift = isDriftType(incident.type)
  const showSummary = hasTicketSummary(incident, facts)
  const compactDrift = isDrift && showSummary
  const singleDriftItem =
    compactDrift && rows.length === 1 && incident.open_items <= 1
  const sanitizedEvidence = sanitizedRecord(incident.evidence)
  const evidenceDuplicated = Boolean(
    singleItem &&
    sanitizedEvidence &&
    evidenceMatches(incident.evidence, singleItem.body)
  )

  const metadataFacts: [string, React.ReactNode][] = []
  if (!compactDrift) {
    metadataFacts.push(
      ["Opened", formatDate(incident.opened_at)],
      ["Last seen", formatDate(incident.last_seen_at)],
      ["Open records", incident.open_items]
    )
  } else if (incident.open_items > 1) {
    metadataFacts.push(["Open records", incident.open_items])
  }
  if (incident.items_dropped > 0)
    metadataFacts.push(["Not kept past its cap", incident.items_dropped])
  if (incident.hold) metadataFacts.push(["Holds", incident.hold])
  if (incident.expires_at)
    metadataFacts.push(["Ends by itself", formatDate(incident.expires_at)])
  if (incident.acknowledged_at)
    metadataFacts.push([
      "Acknowledged",
      `${formatDate(incident.acknowledged_at)} · ${incident.acknowledged_by ?? ""}`,
    ])
  if (incident.snoozed_until)
    metadataFacts.push(["Snoozed until", formatDate(incident.snoozed_until)])
  if (incident.resolved_at)
    metadataFacts.push([
      incident.status === "dismissed" ? "Dismissed" : "Resolved",
      `${formatDate(incident.resolved_at)} · ${incident.resolved_by ?? "OpenRails"}`,
    ])
  if (incident.reason) metadataFacts.push(["Reason", incident.reason])

  const technicalMeta = compactDrift
    ? {
        incident_type: incident.type,
        subject: incident.subject,
        ...(incident.provider ? { provider: incident.provider } : {}),
        ...(incident.psp_id ? { psp_id: incident.psp_id } : {}),
        ...(incident.fix ? { fix: incident.fix } : {}),
        ...(incident.action ? { action: incident.action } : {}),
      }
    : undefined

  return (
    <TooltipProvider>
      <div className="flex flex-col gap-4" data-incident={incident.id}>
        <Link
          to={
            incident.deployment
              ? "/ops/incidents?scope=deployment"
              : "/ops/incidents"
          }
          className="text-sm underline"
        >
          ← Incidents
        </Link>
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div className="grid min-w-0 gap-2">
            <div className="flex flex-wrap items-center gap-2">
              <Badge
                variant="secondary"
                className={severityTone[incident.severity] ?? ""}
              >
                {incident.severity}
              </Badge>
              <h1 className="text-2xl font-semibold tracking-tight">
                {incident.label}
              </h1>
            </div>
            {!compactDrift && (
              <p className="text-xs [overflow-wrap:anywhere] text-muted-foreground">
                {[
                  incident.type,
                  incident.subject,
                  incident.provider,
                  incident.psp_id,
                ]
                  .filter(Boolean)
                  .join(" · ")}
              </p>
            )}
            <IncidentBadges incident={incident} detail />
            {incident.acknowledged_at && (
              <p
                className="text-xs text-muted-foreground"
                data-testid="incident-acknowledged-note"
              >
                Acknowledged by {incident.acknowledged_by ?? "—"} ·{" "}
                {formatDate(incident.acknowledged_at)}
              </p>
            )}
          </div>
          <IncidentControls incident={incident} />
        </div>
        {showSummary && (
          <IncidentSummaryCard
            incident={incident}
            facts={facts}
            compact={singleDriftItem}
          />
        )}
        {!compactDrift && (
          <section className="grid max-w-prose gap-1 text-sm">
            <p data-testid="incident-fix">{incident.fix}</p>
            {incident.action && (
              <p className="[overflow-wrap:anywhere] text-muted-foreground">
                {incident.action}
              </p>
            )}
            {!incident.deployment && incident.hold && canReadOutbox && (
              <p>
                <Link to="/ops/pending-actions" className="underline">
                  Review queued writes in Provider Outbox
                </Link>
              </p>
            )}
          </section>
        )}
        {metadataFacts.length > 0 && (
          <dl className="grid grid-cols-2 gap-3 text-sm sm:grid-cols-3">
            {metadataFacts.map(([label, value]) => (
              <div key={label}>
                <dt className="text-muted-foreground">{label}</dt>
                <dd className="[overflow-wrap:anywhere]">{value}</dd>
              </div>
            ))}
          </dl>
        )}
        {sanitizedEvidence &&
          !evidenceDuplicated &&
          (showSummary ? (
            <TechnicalDetails value={sanitizedEvidence} meta={technicalMeta} />
          ) : (
            <section className="grid gap-2" data-testid="incident-evidence">
              <h2 className="text-sm font-medium">What OpenRails saw</h2>
              <Body value={sanitizedEvidence} />
            </section>
          ))}
        <IncidentItems
          incident={incident}
          rows={rows}
          isPending={itemsQuery.isPending}
          isFetching={itemsQuery.isFetching}
          nextCursor={itemsQuery.data?.next_cursor}
          pages={pages}
          collapseBody={evidenceDuplicated || showSummary}
          singleDriftItem={singleDriftItem}
          technicalMeta={technicalMeta}
        />
      </div>
    </TooltipProvider>
  )
}
