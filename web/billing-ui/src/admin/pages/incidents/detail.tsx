import * as React from "react"
import { useQuery } from "@tanstack/react-query"

import { DuplicateResolutionsCard } from "#orba/components/duplicate-resolutions-card"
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
  formatUnlinkedReversalText,
  hasTicketSummary,
  humanizeIncidentText,
  sanitizedRecord,
  sharedItemsCustomerId,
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
    rows.length === 1 && !itemsQuery.data?.next_cursor && !pages.cursor
      ? rows[0]
      : undefined
  const sharedCustomerId = singleItem
    ? undefined
    : sharedItemsCustomerId(rows, {
        hasMore: Boolean(itemsQuery.data?.next_cursor),
        hasPrev: Boolean(pages.cursor),
        itemsDropped: incident.items_dropped,
        openItems: open ? incident.open_items : undefined,
      })
  const baseFacts = extractIncidentFacts(incident, singleItem?.body)
  const facts =
    !baseFacts.customerId && sharedCustomerId
      ? { ...baseFacts, customerId: sharedCustomerId }
      : baseFacts
  const isDrift = isDriftType(incident.type)
  const showSummary =
    hasTicketSummary(incident, facts) || Boolean(sharedCustomerId)
  const compactDrift = isDrift && showSummary
  const singleDriftItem =
    compactDrift && rows.length === 1 && incident.open_items <= 1
  const singleOpenItemDismiss =
    open &&
    !incident.hold &&
    Boolean(singleItem && !singleItem.cleared_at) &&
    incident.open_items <= 1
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
      ["Open records", incident.open_items.toLocaleString()]
    )
  } else if (incident.open_items > 1) {
    metadataFacts.push(["Open records", incident.open_items.toLocaleString()])
  }
  if (incident.items_dropped > 0)
    metadataFacts.push([
      "Not kept past its cap",
      incident.items_dropped.toLocaleString(),
    ])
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
          <IncidentControls
            incident={incident}
            hideDismiss={singleOpenItemDismiss}
          />
        </div>
        {showSummary && (
          <IncidentSummaryCard
            incident={incident}
            facts={facts}
            compact={singleDriftItem}
          />
        )}
        {incident.type === "drift.duplicate_billing" && !incident.deployment && (
          <DuplicateResolutionsCard incidentId={incident.id} hideWhenEmpty />
        )}
        {!compactDrift && (
          <section className="grid max-w-prose gap-1 text-sm">
            {!(
              incident.type === "pull.reversal.unlinked" && incident.action
            ) && (
              <p data-testid="incident-fix">
                {humanizeIncidentText(incident.fix)}
              </p>
            )}
            {incident.action &&
              !(
                incident.type === "pull.charge.after_cancel" && showSummary
              ) && <IncidentActionNote incident={incident} />}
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
        <IncidentItemsOverflowBanner itemsDropped={incident.items_dropped} />
        <IncidentItems
          incident={incident}
          rows={rows}
          isPending={itemsQuery.isPending}
          isFetching={itemsQuery.isFetching}
          nextCursor={itemsQuery.data?.next_cursor}
          pages={pages}
          collapseBody={evidenceDuplicated || showSummary}
          singleDriftItem={singleDriftItem}
          summaryCustomerId={showSummary ? facts.customerId : undefined}
          technicalMeta={technicalMeta}
        />
      </div>
    </TooltipProvider>
  )
}

export function IncidentItemsOverflowBanner({
  itemsDropped,
}: {
  itemsDropped: number
}) {
  if (itemsDropped <= 0) return null
  return (
    <div
      role="alert"
      data-testid="incident-items-dropped-banner"
      className="rounded-md border border-amber-500/40 bg-amber-500/15 px-3 py-2.5 text-sm text-amber-950 dark:border-amber-400/30 dark:bg-amber-500/20 dark:text-amber-100"
    >
      <p className="font-semibold">Item display cap reached</p>
      <p className="mt-0.5 text-xs">
        {itemsDropped.toLocaleString()}{" "}
        {itemsDropped === 1 ? "sighting" : "sightings"} past the 10,000-item
        cap {itemsDropped === 1 ? "was" : "were"} not stored. Repeats of one
        item count again, so this is not a count of distinct items.
      </p>
    </div>
  )
}

function IncidentActionNote({ incident }: { incident: Incident }) {
  if (incident.type === "hold.controls" && !incident.deployment) {
    const providerAccessLink = (
      <Link to="/settings/psps#provider-access" className="underline">
        Settings › Payment providers
      </Link>
    )
    const subject = incident.subject ?? ""
    const raw = incident.action ?? ""
    if (
      subject === "readonly" ||
      raw.includes("openrails merchant writes limited")
    ) {
      return (
        <p
          className="[overflow-wrap:anywhere] text-muted-foreground"
          data-testid="incident-action-note"
        >
          Provider operations wait while writes are read-only. Raise writes to
          Limited (for person-requested actions) or Full (for all automated
          billing) in {providerAccessLink} once it is safe; waiting operations
          then run automatically.
        </p>
      )
    }
    if (
      subject === "limited" ||
      raw.includes("openrails merchant writes full")
    ) {
      return (
        <p
          className="[overflow-wrap:anywhere] text-muted-foreground"
          data-testid="incident-action-note"
        >
          Automated operations wait while writes are Limited. Switch writes to
          Full in {providerAccessLink}, or release them using the controls
          above once it is safe.
        </p>
      )
    }
    if (
      subject === "destructive" ||
      raw.includes("openrails merchant destructive arm")
    ) {
      return (
        <p
          className="[overflow-wrap:anywhere] text-muted-foreground"
          data-testid="incident-action-note"
        >
          Destructive provider operations wait while approval is required.
          Review them in Provider Outbox or update approval settings in{" "}
          {providerAccessLink}.
        </p>
      )
    }
  }
  if (incident.type === "pull.reversal.unlinked" && incident.action) {
    const formatted = formatUnlinkedReversalText(incident.action)
    const parts = formatted.split(/(sub_[0-9a-fA-F-]{8,})/g)
    return (
      <p
        className="[overflow-wrap:anywhere] text-muted-foreground"
        data-testid="incident-action-note"
      >
        {parts.map((part, i) =>
          /^sub_[0-9a-fA-F-]{8,}$/.test(part) ? (
            <Link
              key={i}
              to={`/subscriptions/${encodeURIComponent(part)}`}
              className="font-mono text-foreground underline underline-offset-2"
            >
              {part}
            </Link>
          ) : (
            <React.Fragment key={i}>{part}</React.Fragment>
          )
        )}
      </p>
    )
  }
  return (
    <p
      className="[overflow-wrap:anywhere] text-muted-foreground"
      data-testid="incident-action-note"
    >
      {humanizeIncidentText(incident.action ?? "")}
    </p>
  )
}
